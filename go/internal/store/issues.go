// issues.go — issue/comment write + read primitives (Achse 02, Welle I-D,
// K2 "Store+Tier" form). Issues and comments are ordinary context_blocks
// (type_name issue/comment, migration 084 seeds) — they inherit scope
// isolation, RRF, guard and dream for free (vision 019e83df-9666). This file is
// the STORE logic; both the manage operator transport (context_manage_issues.go)
// and the later REST issue surface (W6/W7) call THESE functions — one logic,
// two transports (the type-* / §4.1 house pattern, docs/api.md).
//
// Identity (design/02 §3.5): issue writes NEVER go through UpsertBlock (its
// (category,title,scope) conflict target is wrong for issues — titles change and
// two issues may share a title). Instead: insert-once + update-by-id, with a
// per-scope local sequence stamped as a "#L<seq>" title prefix so the partial
// unique index uq_context_category_title_scope (005) can never 23505 two issues
// of the same human title. The local sequence lives in metadata.local_seq
// (allocated under a per-scope pg_advisory_xact_lock, written by ctx alone:
// issueCtxKeys) — NOT in a counter column:
// the context_forge_repos.local_seq counter of design §3.5 belongs to the forge
// wave I-F/M080, which does not ship here, and this wave adds no table/column.
//
// Scope isolation (fail-closed, §5.2):
//   - InsertIssueBlock: scope ∈ writableScopes (else ErrIssueScope).
//   - InsertCommentBlock: scope is ALWAYS the PARENT's scope (never the request),
//     and it composes store.PutBlockParent, which re-asserts child.scope ==
//     parent.scope ∈ writableScopes in the same Tx (comment-scope invariant).
//   - GetIssue/ListIssues: filtered through readScopes (+ block grants) — a
//     foreign-key holder sees an empty result, never a foreign row.
package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/derived"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Issue/comment type + category names (registry vocabulary, migration 084).
const (
	IssueTypeName   = "issue"
	CommentTypeName = "comment"
)

// Body cap: mirror the /api/store 50 KB cap (context_store.go, design/02 §5.5) —
// issue/comment bodies are attacker-controlled markdown; over-length is the
// caller's error (the handler truncates + flags for the forge path in I-F, but
// the store rejects a raw over-cap write fail-closed).
const maxIssueBodyBytes = 50 * 1024

// Sentinel errors. The handler maps ErrIssueNotFound/ErrIssueScope to a uniform
// 404 (no existence oracle for foreign block ids, §5.2); ErrIssueBody to 422.
// Transition errors bubble up from blocktype (ErrInvalidTransition &c → 422).
var (
	// ErrIssueNotFound — the target issue does not exist, is archived, or is
	// invisible/foreign to the caller (uniform, no oracle).
	ErrIssueNotFound = errors.New("store: issue not found")
	// ErrIssueScope — the requested write scope is not writable by the caller.
	ErrIssueScope = errors.New("store: issue scope not writable")
	// ErrIssueBody — the body exceeds the persistence cap.
	ErrIssueBody = errors.New("store: issue body exceeds cap")
	// ErrIssueTitle — the title of an issue, or the author a comment's title is
	// built with, is longer than MaxTagBytes. The unique index on the title
	// refused it once the row was written, a server fault to the caller.
	ErrIssueTitle = fmt.Errorf("store: title or author exceeds %d bytes", MaxTagBytes)
	// ErrCommentParentRequired — a comment write carried no parent (a comment is
	// a required-parent block; creating one orphaned is the §9.1a orphan case).
	ErrCommentParentRequired = errors.New("store: comment requires a parent issue")
	// ErrReservedMetadata — the write carries the derived layer's provenance key
	// in client-supplied metadata (I7/S3b, design D-01 §4.3.1).
	//
	// The gate lives HERE and not only at the seven issue entry points
	// (handler/context_manage_issues.go ×3, handler/project_issues_write.go ×3,
	// handler/mcp_issues.go ×2) because this domain has already cost two review
	// rounds exactly that way: a gate on N of N+1 doors is a convention. Every
	// issue write in the tree passes InsertIssueBlock, InsertCommentBlock or
	// UpdateIssueBlock, so three checks cover eight entries and the ninth that
	// has not been written yet.
	//
	// Why it matters on THIS domain in particular: issue metadata is the only
	// client-supplied map in the tree that is MERGED into an existing row
	// (`metadata = metadata || $n::jsonb`), and since the archive verbs learned
	// the provenance exclusion, a planted key made the block unremovable by any
	// client verb — the issue domain has no delete, and manage-delete and
	// guard-resolve both answer 403. Client-creatable and client-unremovable is
	// a class this store must not have.
	ErrReservedMetadata = errors.New("store: 'provenance' is the derived layer's metadata key — not client-writable")
	// ErrIssueMilestone — the write would set, change or remove the milestone
	// of an issue (metadata.milestone, issue #508). The pull writes it and the
	// push never sends it: a local milestone was accepted, recorded as the
	// base by the next push and undone by the next remote edit, without a
	// conflict. A write that leaves the milestone as it is passes, so a caller
	// may send back the document it read.
	ErrIssueMilestone = errors.New("store: an issue's milestone comes from the forge — a local write cannot set, change or remove it")
)

// milestoneChangedCol is the RETURNING column by which every local write that
// can reach an issue's metadata answers ErrIssueMilestone: true when the
// written row is an issue and its milestone is not the one it had (old/new in
// RETURNING, PostgreSQL 18; old is NULL for a new row, whose milestone was
// none). An absent key, null and the empty string are one, no milestone; any
// other value is compared as JSON, so 5 is not "5" (the projection reads
// strings alone and would see none). The write has happened when it answers
// true, so its caller ends the transaction with the error.
// PullCreateIssueBlock and PullUpdateIssueBlock, the forge's writers, do not
// read it.
const milestoneChangedCol = `('` + IssueTypeName + `' IN (COALESCE(old.type_name, new.type_name), new.type_name)
	AND COALESCE(NULLIF(old.metadata->'milestone', 'null'), '""') <> COALESCE(NULLIF(new.metadata->'milestone', 'null'), '""'))`

// rejectReservedMetadata is the one guard behind ErrReservedMetadata, sharing
// its predicate with the handler gate through derived.HasProvenance.
func rejectReservedMetadata(metadata map[string]any) error {
	if derived.HasProvenance(metadata) {
		return ErrReservedMetadata
	}
	return nil
}

// issuePrefixRe matches the leading ctx number prefix of an issue title:
// "#L<seq>" (local, this wave) or "#<nr>" (forge, I-F). Group 1 is the prefix
// without the trailing space. Used to preserve the prefix across a title edit
// and to build the comment title (design/02 §3.1/§3.6).
var issuePrefixRe = regexp.MustCompile(`^(#L?\d+)(?:\s|$)`)

// issueTitlePrefixRe is the prefix a title edit keeps (UpdateIssueBlock): an
// issue's "#L<seq>"/"#<nr>", or a comment's "<issue prefix>.cL<seq>" (the
// title InsertCommentBlock builds, which the forge push cascade renames to
// "#<nr>.cL<seq>"). issuePrefixRe alone does not match a comment title, so an
// edit of a comment's title dropped its prefix (issue #275).
var issueTitlePrefixRe = regexp.MustCompile(`^(#L?\d+(?:\.cL\d+)?)(?:\s|$)`)

// IssueFields carries the fields of an issue create. Title is the HUMAN title
// WITHOUT the ctx prefix — InsertIssueBlock derives "#L<seq>". Status is the
// workflow status to stamp ("" ⇒ NULL); the handler resolves it from the type
// config (WorkflowInitial) and validates a caller-supplied status.
type IssueFields struct {
	Scope    string
	Title    string
	Content  string
	Tags     []string
	Metadata map[string]any
	Status   string
}

// IssueUpdate is the by-id PATCH shape (nil = leave unchanged). Title is the new
// HUMAN title; the "#L<seq>" prefix is preserved. Metadata is JSONB-merged onto
// the existing metadata, without ctx's own keys (issueCtxKeys).
type IssueUpdate struct {
	Title    *string
	Content  *string
	Tags     []string
	Metadata map[string]any
	Status   *string
}

// checkCaps refuses an update whose body, title or tags are over their caps.
func (u IssueUpdate) checkCaps() error {
	switch {
	case u.Content != nil && len(*u.Content) > maxIssueBodyBytes:
		return ErrIssueBody
	case u.Title != nil && len(*u.Title) > MaxTagBytes:
		return ErrIssueTitle
	case TagOverCap(u.Tags):
		return ErrTagOverCap
	}
	return nil
}

// bounded is what the update writes into the tags and the metadata of its row,
// over arguments it appends to args. The metadata is merged, without the
// guard's keys (issue #238) and without issueCtxKeys, so the row, an issue or
// a comment, keeps its own.
func (u IssueUpdate) bounded(args []any) (boundedWrite, []any) {
	var w boundedWrite
	if u.Tags != nil {
		args = append(args, u.Tags)
		w.tags = fmt.Sprintf("$%d::text[]", len(args))
	}
	if u.Metadata != nil {
		args = append(args, stripIssueKeys(stripGuardKeys(u.Metadata)))
		w.metadata = fmt.Sprintf("context_blocks.metadata || $%d::jsonb", len(args))
	}
	return w, args
}

// commentAuthorDefault is the author of a comment that names none.
const commentAuthorDefault = "anon"

// CommentFields carries the fields of a comment create. There is deliberately
// NO scope field: the comment ALWAYS inherits the parent issue's scope (§5.2).
type CommentFields struct {
	Author   string
	Content  string
	Metadata map[string]any
	// ForgeCommentID is the forge's id of a comment the pull brings, noted in
	// the metadata with Truncated, whether Content is the start of a longer
	// body; 0 for a local one.
	ForgeCommentID int64
	Truncated      bool
}

// scopeIn reports whether scope is in the allowed set.
func scopeIn(scope string, allowed []string) bool {
	for _, s := range allowed {
		if s == scope {
			return true
		}
	}
	return false
}

// maxLocalSeq is the highest number that counts: PostgreSQL's largest integer,
// the type the numbers were counted in before their key was ctx's
// (issueCtxKeys). ctx gave none above it, so one that is there, or one that is
// no whole number from 1 up, is what a caller wrote then.
const maxLocalSeq = math.MaxInt32

// numbering is one sequence of numbers: a scope's issues or an issue's comments.
type numbering struct {
	lock            string // the name of its advisory lock
	where           string // its rows, with $1 = arg
	arg             any
	category, scope string // of the block that takes the number
	title           func(seq int) string
}

// nextLocalSeq allocates the next number of n and the title that carries it,
// under a pg_advisory_xact_lock, serialising concurrent creates so two writers
// never pick the same number. The lock is transaction-scoped (released at
// commit/rollback). The number follows the highest metadata.local_seq over the
// relevant rows, INCLUDING archived ones, without what ctx never gave
// (maxLocalSeq).
//
// It is the first of that run whose title no active block has: any write may
// store a block under category issue or comment, and two issues share a number
// after one was moved here from another scope. Where the run has no room, the
// highest number standing at the top, the next lower gap gives it.
func nextLocalSeq(ctx context.Context, tx pgx.Tx, n numbering) (seq int, title string, err error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, n.lock); err != nil {
		return 0, "", fmt.Errorf("issue seq: advisory lock: %w", err)
	}
	// The CASE keeps the cast from a value that is no number; OFFSET 0 has it
	// evaluated once per row, not once per condition on v.
	numbers := fmt.Sprintf(`SELECT v FROM (
		SELECT CASE WHEN jsonb_typeof(metadata->'`+localSeqKey+`') = 'number' THEN (metadata->'`+localSeqKey+`')::numeric END AS v
		  FROM context_blocks WHERE %s OFFSET 0) AS stored
		 WHERE v BETWEEN 1 AND %d AND v = trunc(v)`, n.where, maxLocalSeq)
	first, last := 0, maxLocalSeq // the numbers of the run
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(v), 0)::bigint + 1 FROM (`+numbers+`) AS given`, n.arg).Scan(&first); err != nil {
		return 0, "", fmt.Errorf("issue seq: max: %w", err)
	}
	for {
		for seq := first; seq <= last; seq++ {
			title := n.title(seq)
			var taken bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_blocks
				WHERE `+LiveIdentitySQL("$1", "$2", "$3")+`)`, n.category, title, n.scope).Scan(&taken); err != nil {
				return 0, "", fmt.Errorf("issue seq: title: %w", err)
			}
			if !taken {
				return seq, title, nil
			}
		}
		if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT v::bigint + 1, COALESCE(after::bigint - 1, %d)
			  FROM (SELECT v, lead(v) OVER (ORDER BY v) AS after FROM (SELECT 0 AS v UNION ALL `+numbers+`) AS given) AS run
			 WHERE v < $2 AND (after IS NULL OR after > v + 1) ORDER BY v DESC LIMIT 1`, maxLocalSeq), n.arg, first-1).Scan(&first, &last); err != nil {
			return 0, "", fmt.Errorf("issue seq: no number is free: %w", err)
		}
	}
}

// issueCols is the shared RETURNING/SELECT projection for issue rows: the
// GetBlock columns plus workflow_status (M077), with the metadata expression
// supplied by the caller. One column list so insert/get/update never drift.
func issueCols(metadataExpr string) string {
	return `id, category, tags, title, content, ` + metadataExpr + `, scope,
	sensitivity, sensitivity_source, type_name, lifecycle_state, type_source,
	COALESCE(workflow_status, ''), created_at, updated_at`
}

// issueScanCols projects metadata verbatim. It serves the RETURNING of the
// insert paths (InsertIssueBlock, InsertCommentBlock, the forge pull-create),
// whose fresh rows carry no guard decision — whatever metadata they hold is
// what the caller just sent — and the forge pull updates, whose result never
// reaches a response.
var issueScanCols = issueCols("metadata")

// issueScanColsRedacted is the projection of every path that hands an
// EXISTING issue or comment row to a caller (GetIssue, ListComments,
// CommentPageSQL, the UpdateIssueBlock RETURNING): metadata goes through
// guardRedactedMetadataSQL, so a guard_matched_id naming a block outside
// scopesParam is dropped, as on GetBlock (§F-§2). Native issues and comments
// never carry a foreign match (the issue guard is same-scope, comments are
// not checked), but a knowledge block re-typed to issue keeps its guard
// metadata. scopesParam is a code-owned SQL expression of type text[] at
// every call site.
func issueScanColsRedacted(scopesParam string) string {
	return issueCols(guardRedactedMetadataSQL(scopesParam))
}

// scanIssue scans one row in issueScanCols order into a Block; extra receives
// the columns a statement returns after them (textChangedCol).
func scanIssue(row pgx.Row, extra ...any) (*Block, error) {
	b := &Block{}
	err := row.Scan(append([]any{&b.ID, &b.Category, &b.Tags, &b.Title, &b.Content, &b.Metadata, &b.Scope,
		&b.Sensitivity, &b.SensitivitySource, &b.TypeName, &b.LifecycleState, &b.TypeSource,
		&b.WorkflowStatus, &b.CreatedAt, &b.UpdatedAt}, extra...)...)
	return b, err
}

// textChangedCol is the RETURNING column of an UPDATE that tells whether it
// replaced the block's title or content by a different value (old/new in
// RETURNING, PostgreSQL 18) — the embed input. The by-id writers of the issue
// domain invalidate the vector on it, as UpdateBlock does (issue #236): a
// field sent with the value the row holds leaves the vector current.
const textChangedCol = `(old.title IS DISTINCT FROM new.title OR old.content IS DISTINCT FROM new.content)`

// InsertIssueBlock creates a local issue block (type issue) with a "#L<seq>"
// title prefix, workflow_status = f.Status, type_source='manual' (so the
// auto-classifier never re-types it). Fail-closed on a non-writable scope and on
// an over-cap body. Tx-bound (design §4.2). embedding stays NULL ⇒ the scheduler
// backfill embeds it.
func InsertIssueBlock(ctx context.Context, tx pgx.Tx, f IssueFields, writableScopes []string) (*Block, error) {
	if !scopeIn(f.Scope, writableScopes) {
		return nil, ErrIssueScope
	}
	if err := rejectReservedMetadata(f.Metadata); err != nil { // I7/S3b
		return nil, err
	}
	if len(f.Content) > maxIssueBodyBytes {
		return nil, ErrIssueBody
	}
	if len(f.Title) > MaxTagBytes {
		return nil, ErrIssueTitle
	}
	if TagOverCap(f.Tags) {
		return nil, ErrTagOverCap
	}
	// The request's key, the first lock of the caller's transaction (issue
	// #555, holdRequestKey; issueTx and the forge's apply open it for this).
	if err := holdRequestKey(ctx, tx, f.Scope); err != nil {
		return nil, err
	}
	seq, title, err := nextLocalSeq(ctx, tx, numbering{
		lock: "ctx-issue-seq:" + f.Scope, where: "scope = $1 AND type_name = '" + IssueTypeName + "'", arg: f.Scope,
		category: IssueTypeName, scope: f.Scope,
		title: func(seq int) string { return fmt.Sprintf("#L%d %s", seq, f.Title) },
	})
	if err != nil {
		return nil, err
	}
	meta := stripIssueKeys(stripGuardKeys(f.Metadata)) // not the caller's (issueCtxKeys, issue #238)
	if meta == nil {
		meta = map[string]any{}
	}
	meta[localSeqKey] = seq
	tags := f.Tags
	if tags == nil {
		tags = []string{}
	}
	if err := blockBoundsOf(ctx).check(blockSizes{}, sizesOf(tags, meta)); err != nil {
		return nil, err
	}
	var status any
	if f.Status != "" {
		status = f.Status
	}
	times := temporalExtraction(f.Content)
	row := tx.QueryRow(ctx, `
		INSERT INTO context_blocks
		  (category, tags, title, content, metadata, scope, type_name, type_source, workflow_status, content_times)
		VALUES ($1, $2, $3, $4, $5, $6, '`+IssueTypeName+`', 'manual', $7, $8::timestamptz[])
		RETURNING `+issueScanCols+`, `+milestoneChangedCol,
		IssueTypeName, tags, title, f.Content, meta, f.Scope, status, times)
	var milestone bool
	b, err := scanIssue(row, &milestone)
	if err != nil {
		return nil, fmt.Errorf("store: insert issue: %w", blockIdentityTaken(err))
	}
	if milestone {
		return nil, ErrIssueMilestone
	}
	b.handDates(f.Content, times)
	return b, nil
}

// InsertCommentBlock creates a comment block (type comment) under parentID. The
// scope is ALWAYS the parent's (never the request) — the comment-scope invariant
// (§5.2). It composes store.PutBlockParent, which re-asserts the invariant and
// that the scope is writable in the same Tx (defence in depth). The comment
// title is "<parent-prefix>.cL<seq> <author>" (per-parent local sequence).
// A missing/foreign/invisible parent ⇒ ErrLinkScopeViolation (via PutBlockParent,
// uniform no-oracle); an empty parentID ⇒ ErrCommentParentRequired (orphan
// prevention for the required-parent comment type, §9.1a).
func InsertCommentBlock(ctx context.Context, tx pgx.Tx, parentID string, f CommentFields, writableScopes []string) (*Block, error) {
	if parentID == "" {
		return nil, ErrCommentParentRequired
	}
	if err := rejectReservedMetadata(f.Metadata); err != nil { // I7/S3b
		return nil, err
	}
	if len(f.Content) > maxIssueBodyBytes {
		return nil, ErrIssueBody
	}
	if len(f.Author) > MaxTagBytes {
		return nil, ErrIssueTitle
	}
	// Resolve the parent scope + title prefix + local_seq under FOR SHARE (the
	// scope must not change between here and the child insert/PutBlockParent).
	var parentScope, parentTitle string
	err := tx.QueryRow(ctx,
		`SELECT scope, title FROM context_blocks WHERE id = $1::uuid AND NOT is_archived FOR SHARE`,
		parentID).Scan(&parentScope, &parentTitle)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrLinkScopeViolation // uniform: unknown parent = foreign parent
	}
	if err != nil {
		return nil, fmt.Errorf("store: comment parent lookup: %w", err)
	}
	if !scopeIn(parentScope, writableScopes) {
		return nil, ErrLinkScopeViolation
	}

	author := strings.TrimSpace(f.Author)
	if author == "" {
		author = commentAuthorDefault
	}
	prefix := parentTitle
	if m := issuePrefixRe.FindStringSubmatch(parentTitle); m != nil {
		prefix = m[1]
	}
	seq, title, err := nextLocalSeq(ctx, tx, numbering{
		lock: "ctx-comment-seq:" + parentID, where: "parent_id = $1::uuid AND type_name = '" + CommentTypeName + "'", arg: parentID,
		category: CommentTypeName, scope: parentScope,
		title: func(seq int) string { return fmt.Sprintf("%s.cL%d %s", prefix, seq, author) },
	})
	if err != nil {
		return nil, err
	}
	meta := stripIssueKeys(stripGuardKeys(f.Metadata)) // not the caller's (issueCtxKeys, issue #238)
	if meta == nil {
		meta = map[string]any{}
	}
	meta[localSeqKey] = seq
	if f.ForgeCommentID != 0 {
		meta[forgeCommentIDKey], meta[ForgeTruncated] = f.ForgeCommentID, f.Truncated
	}
	if _, ok := meta["author"]; !ok {
		meta["author"] = author
	}
	if err := blockBoundsOf(ctx).check(blockSizes{}, sizesOf(nil, meta)); err != nil {
		return nil, err
	}

	// Insert the comment in the PARENT's scope (never the request scope), then
	// set parent_id via PutBlockParent (re-validates the invariant, §5.2).
	times := temporalExtraction(f.Content)
	row := tx.QueryRow(ctx, `
		INSERT INTO context_blocks
		  (category, tags, title, content, metadata, scope, type_name, type_source, content_times)
		VALUES ($1, '{}', $2, $3, $4, $5, '`+CommentTypeName+`', 'manual', $6::timestamptz[])
		RETURNING `+issueScanCols,
		CommentTypeName, title, f.Content, meta, parentScope, times)
	b, err := scanIssue(row)
	if err != nil {
		return nil, fmt.Errorf("store: insert comment: %w", blockIdentityTaken(err))
	}
	if err := PutBlockParent(ctx, tx, b.ID, parentID, writableScopes); err != nil {
		return nil, err // ErrLinkScopeViolation on any scope/existence breach
	}
	b.handDates(f.Content, times)
	return b, nil
}

// GetIssue loads one issue/comment block by id with its workflow_status,
// filtered through readScopes (+ block grants) — a foreign/invisible id reads as
// ErrIssueNotFound (no oracle). It is type-restricted to issue/comment so it is
// an issue-domain surface, not a general block getter.
func GetIssue(ctx context.Context, pool *pgxpool.Pool, id string, readScopes, grantedBlockIDs []string) (*Block, error) {
	if err := RequireScopes(readScopes); err != nil {
		return nil, err
	}
	if grantedBlockIDs == nil {
		grantedBlockIDs = []string{}
	}
	row := pool.QueryRow(ctx, `
		SELECT `+issueScanColsRedacted("$2")+`
		FROM context_blocks
		WHERE id = $1 AND NOT is_archived
		  AND type_name = ANY(ARRAY['`+IssueTypeName+`','`+CommentTypeName+`'])
		  AND (scope = ANY($2::text[]) OR id = ANY($3::uuid[]))
		LIMIT 1`,
		id, readScopes, grantedBlockIDs)
	b, err := scanIssue(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrIssueNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get issue: %w", err)
	}
	return b, nil
}

// ListComments returns the comment children of parentID, visibility-filtered
// (readScopes + grants), oldest first (thread order). Used by issue-get to
// hydrate the thread. Fail-closed on empty readScopes.
func ListComments(ctx context.Context, pool *pgxpool.Pool, parentID string, readScopes, grantedBlockIDs []string) ([]*Block, error) {
	if err := RequireScopes(readScopes); err != nil {
		return nil, err
	}
	if grantedBlockIDs == nil {
		grantedBlockIDs = []string{}
	}
	rows, err := pool.Query(ctx, `
		SELECT `+issueScanColsRedacted("$2")+`
		FROM context_blocks
		WHERE parent_id = $1::uuid AND NOT is_archived
		  AND type_name = '`+CommentTypeName+`'
		  AND (scope = ANY($2::text[]) OR id = ANY($3::uuid[]))
		ORDER BY created_at ASC, id ASC`,
		parentID, readScopes, grantedBlockIDs)
	if err != nil {
		return nil, fmt.Errorf("store: list comments: %w", err)
	}
	defer rows.Close()
	var out []*Block
	for rows.Next() {
		b, err := scanIssue(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan comment: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// IssueListQuery is the board/list page request. It is a thin issue-typed façade
// over WorkflowListQuery (the I-B primitive ListWorkflowBlocks) — one listing
// mechanism, no duplicate keyset/merge logic (M072/M075 no-duplication line).
type IssueListQuery struct {
	Scopes   []string // caller ReadScopes intersection (fail-closed: empty ⇒ error)
	Status   string   // one board column; "" ⇒ per-status merge over Statuses
	Statuses []string // the issue type's config status set (required when Status "")
	Labels   []string // AND post-filter over metadata->'labels' (§3.3)
	Limit    int      // clamped ≤ 100
	Cursor   *WorkflowCursor
}

// ListIssues returns one keyset page of issue blocks + the next cursor. It fixes
// TypeName to "issue" and delegates to ListWorkflowBlocks: status-filtered = one
// index range scan; status-unfiltered = the per-status k-way merge (§3.3/§6.2).
func ListIssues(ctx context.Context, pool *pgxpool.Pool, q IssueListQuery) ([]WorkflowBlockRow, *WorkflowCursor, error) {
	return ListWorkflowBlocks(ctx, pool, WorkflowListQuery{
		Scopes:   q.Scopes,
		TypeName: IssueTypeName,
		Status:   q.Status,
		Statuses: q.Statuses,
		Labels:   q.Labels,
		Limit:    q.Limit,
		Cursor:   q.Cursor,
	})
}

// UpdateIssueBlock applies a by-id PATCH to an issue, validating a workflow
// status transition against POLICY DATA (set.ValidateTransition — the mechanism,
// the state set is type config) so an invalid transition yields a blocktype
// error the handler maps to 422. The block must be writable (scope ∈
// writableScopes) — a foreign/absent id ⇒ ErrIssueNotFound (no oracle). Title
// keeps its "#L<seq>" prefix; metadata is JSONB-merged (issueCtxKeys survive);
// a title or content that now differs from the stored one invalidates the
// vector (InvalidateEmbeddingTx: it stays searchable, marked stale, until the
// scheduler re-embeds the block) — one sent unchanged does not (issue #236).
// A title change onto the identity of an archived derivative writes nothing
// and returns ErrProvenanceProtected (guardIdentityMove); so does a change of
// an issue's milestone, with ErrIssueMilestone.
func UpdateIssueBlock(ctx context.Context, tx pgx.Tx, id string, u IssueUpdate, set *blocktype.Set, writableScopes []string) (*Block, error) {
	// I7/S3b, ahead of the lookup: this is the one client-supplied metadata map
	// in the tree that is MERGED (`metadata = metadata || $n::jsonb`) rather
	// than replaced, so the key would survive on a row it was never written to.
	if err := rejectReservedMetadata(u.Metadata); err != nil {
		return nil, err
	}
	// Before the lookup locks the row, as UpdateBlock's writers do.
	var times []time.Time
	if u.Content != nil {
		times = temporalExtraction(*u.Content)
	}
	var typeName, curStatus, curTitle, scope string
	// The type restriction is part of the lookup, exactly as in GetIssue
	// (:278-285): this is an issue-domain surface, not a general block writer.
	//
	// W01-2a Nachbesserung (review finding #1, blocker): without it this was
	// the SIXTH write surface and the only one that walks past S3 completely —
	// it never touches store.UpdateBlock, so that function's provenance
	// exclusion cannot see it, and `typeName` was consulted only when a status
	// transition was requested. A PATCH carrying just content/metadata
	// therefore replaced a derivative's content AND its provenance
	// (`metadata = metadata || $n::jsonb`) and answered 200 — the Gate-4 vector
	// through a different verb. Restricting by TYPE closes the derived case and
	// the wider pre-existing class ("an issue verb writes arbitrary blocks") in
	// the same conjunct, and it keeps the no-oracle contract: a non-issue id is
	// ErrIssueNotFound, like a foreign one.
	err := tx.QueryRow(ctx,
		`SELECT type_name, COALESCE(workflow_status,''), title, scope
		 FROM context_blocks
		 WHERE id = $1 AND NOT is_archived
		   AND type_name = ANY(ARRAY['`+IssueTypeName+`','`+CommentTypeName+`'])
		 FOR UPDATE`,
		id).Scan(&typeName, &curStatus, &curTitle, &scope)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrIssueNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: update issue lookup: %w", err)
	}
	if !scopeIn(scope, writableScopes) {
		return nil, ErrIssueNotFound // uniform no-oracle: not writable = not found
	}
	if err := u.checkCaps(); err != nil {
		return nil, err
	}

	set2, err := issueUpdateSet(u, set, typeName, curStatus, curTitle, times)
	if err != nil {
		return nil, err
	}

	// The RETURNING redacts against writableScopes, the set the lookup above
	// already checked — a subset of the caller's read scopes, so the
	// fail-closed direction (see UpdateBlock).
	//
	// A title is the one identity field this verb writes: an update that sends
	// one also returns whether the identity moved, and a move runs the
	// archived-claim probe UpdateBlock runs (guardIdentityMove) — the type
	// restriction above does not bind the category, so an issue or comment
	// that lives in another category could otherwise be renamed onto the
	// identity of an archived derivative.
	idIdx := len(set2.args) + 1
	movedCol := ""
	var moved bool
	extra := []any{}
	if u.Title != nil {
		movedCol = ", " + identityMovedCol
		extra = append(extra, &moved)
	}
	bounds := blockBoundsOf(ctx) // issue #569
	query := fmt.Sprintf(`UPDATE context_blocks SET %s WHERE id = $%d%s RETURNING %s, %s, %s%s`,
		strings.Join(set2.clauses, ", "), idIdx, bounds.fitsSQL(set2.bounded), issueScanColsRedacted(fmt.Sprintf("$%d", idIdx+1)), textChangedCol, milestoneChangedCol, movedCol)
	set2.args = append(set2.args, id, writableScopes)
	var textChanged, milestone bool
	b, err := scanIssue(tx.QueryRow(ctx, query, set2.args...), append([]any{&textChanged, &milestone}, extra...)...)
	if errors.Is(err, pgx.ErrNoRows) { // the lookup holds the row: only the bounds are left to refuse it
		w, args := u.bounded([]any{id})
		err = cmp.Or(bounds.refusal(ctx, tx, w, `id = $1`, args...), err)
	}
	if err != nil {
		return nil, fmt.Errorf("store: update issue: %w", blockIdentityTaken(err))
	}
	if milestone {
		return nil, ErrIssueMilestone
	}
	if moved {
		if err := guardIdentityMove(ctx, tx, b); err != nil {
			return nil, err
		}
	}
	if textChanged {
		if err := InvalidateEmbeddingTx(ctx, tx, id); err != nil {
			return nil, fmt.Errorf("store: update issue: %w", err)
		}
		dropInvalidatedMarks(b)
	}
	if u.Content != nil {
		b.handDates(*u.Content, times)
	}
	return b, nil
}

// issueUpdateSet is the SET list of UpdateIssueBlock: u's fields over an issue
// or comment of typeName that stands at curStatus and carries curTitle; times
// are the dates of the content it sends.
func issueUpdateSet(u IssueUpdate, set *blocktype.Set, typeName, curStatus, curTitle string, times []time.Time) (setClauseBuilder, error) {
	set2 := setClauseBuilder{}
	if u.Status != nil && *u.Status != curStatus {
		if set == nil {
			return set2, fmt.Errorf("store: update issue: type registry not available for transition check")
		}
		if err := set.ValidateTransition(typeName, curStatus, *u.Status); err != nil {
			return set2, err // blocktype sentinel → handler 422
		}
		set2.bind("workflow_status = %s", *u.Status)
	}
	var textChanged []string
	if u.Title != nil {
		prefix := ""
		if m := issueTitlePrefixRe.FindStringSubmatch(curTitle); m != nil {
			prefix = m[1] + " "
		}
		set2.bind("title = %s", prefix+*u.Title)
		textChanged = append(textChanged, fmt.Sprintf("title IS DISTINCT FROM $%d", len(set2.args)))
	}
	if u.Content != nil {
		set2.bind("content = %s", *u.Content)
		textChanged = append(textChanged, fmt.Sprintf("content IS DISTINCT FROM $%d", len(set2.args)))
		set2.bind("content_times = %s::timestamptz[]", times)
	}
	set2.bounded, set2.args = u.bounded(set2.args)
	if u.Tags != nil {
		set2.addLiteral("tags = " + set2.bounded.tags)
	}
	if u.Metadata != nil {
		set2.addLiteral("metadata = " + endedTextMarksSQL(set2.bounded.metadata, textChanged))
	}
	if len(set2.clauses) == 0 {
		return set2, fmt.Errorf("store: update issue: no fields to update")
	}
	set2.addLiteral("updated_at = now()")
	return set2, nil
}

// setClauseBuilder assembles a parametrised SET list for the dynamic issue
// update: bind(tmpl, arg) appends arg and rewrites the single %s in tmpl to the
// next bind placeholder ($1, $2, …); addLiteral appends a no-argument clause.
type setClauseBuilder struct {
	clauses []string
	args    []any
	bounded boundedWrite // what the clauses write into the tags and the metadata
}

func (b *setClauseBuilder) bind(tmpl string, arg any) {
	b.args = append(b.args, arg)
	b.clauses = append(b.clauses, fmt.Sprintf(tmpl, fmt.Sprintf("$%d", len(b.args))))
}

func (b *setClauseBuilder) addLiteral(clause string) {
	b.clauses = append(b.clauses, clause)
}
