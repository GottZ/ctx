// Forge sync SHELL (design/02 §4.5.5, S7/S8): per-project run-state (single-flight
// ⇒ 409 on double-start), fail-closed gates (tenant + issue-policy), the fetch
// loop with offline-first backoff, and the Pull-APPLY seam (I-G). It is the
// on-demand engine behind the forge-sync-start/-status manage actions and, later,
// the periodic scheduler loop — both drive THIS type (audit.go run-state pattern).
package forge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"slices"
	"sync"
	"time"

	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/sealbox"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// backoffBase/backoffCap bound the exponential offline-first backoff
	// (§4.5.3): 1m, 2m, 4m … capped at 1h. A GitHub Retry-After overrides it.
	backoffBase = time.Minute
	backoffCap  = time.Hour
	// defaultMaxConcurrent bounds the daemon-wide count of in-flight syncs
	// (project.sync.max_concurrent, §4.4). NewSyncManager seeds this; SetMaxConcurrent
	// overrides it from config at boot.
	defaultMaxConcurrent = 3
	// defaultRunTimeout is the deadline of one sync run when SetRunTimeout was
	// not called (project.sync.run_timeout, issue #474; config.go carries the
	// same default). Four hours give each of the two pull legs' 1000 pages
	// (maxPagesPerLeg) 7.2 s for its request and its apply.
	defaultRunTimeout = 4 * time.Hour
)

// Sentinel errors surfaced to the manage handler (mapped to 409/422/…).
var (
	ErrSyncRunning     = errors.New("forge sync already running for this project")
	ErrSyncSaturated   = errors.New("forge sync concurrency limit reached")                                    // global semaphore full (§4.4 → 409 + retry_after_s)
	ErrNoTenant        = errors.New("scope has no owning tenant")                                              // found=false gate (S13)
	ErrTenantSuspended = errors.New("owning tenant is suspended")                                              // skip, not proceed
	ErrIssuePolicy     = errors.New("issue type policy not resolvable — deploy Achse-01 T3 + Welle I-C first") // §6.4
	ErrForgeKind       = errors.New("unsupported forge kind (github only)")
)

// ApplyResult is what a Pull-APPLY hook reports back to the run (I-G).
type ApplyResult struct {
	Applied   int
	Conflicts int
	// Skipped counts the fetched entities left unwritten because the fetch is
	// older than the forge observation the mapping records while its content
	// differs from the recorded base (Applier.applyLocked, issue #491) — once
	// per entity and run.
	Skipped int
	// Relist is the earliest forge updated_at of the fetched entities this
	// apply flagged anew, or could not order against the version their
	// mapping records (the same forge stamp after another writer moved the
	// base, with other content — olderOrUnordered); zero for none. The leg
	// saves its cursor no further than it and without an ETag (legCursor),
	// so the next run lists those entities again (issue #509).
	Relist time.Time
	// orphans are the fetched comments whose parent issue has no mapping
	// (ApplyComments skips them); the comment leg holds its cursor for those
	// a later run may still find a parent for (issue #509, holdOrphans).
	orphans []orphanComment
	// refused are the fetched entities this apply could not take in
	// (entityRefused) or the client not read (IssuePage.Unread); the others of
	// the page were applied.
	refused []refusedEntity
}

// orphanComment is a fetched comment whose parent issue is not mapped.
type orphanComment struct {
	id, parent int64
	at         time.Time
}

// relistAt is the earlier of two Relist stamps; a zero one is none.
func relistAt(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}

// IssueApplyFunc applies one fetched page of issues to the corpus — Welle I-G
// (block create/update + context_project_sync_map write + 3-way base_hash). I-F
// wires nil ⇒ the fetch-only no-op: the run fetches, counts and gates but writes
// no blocks and advances no durable fetch cursor (§7 boundary). I-G supplies this
// AND takes over etag/since cursor commit per page.
type IssueApplyFunc func(ctx context.Context, project store.ProjectRow, issues []IssueRemote) (ApplyResult, error)

// CommentApplyFunc applies one fetched page of comments — Welle I-G (comment
// block create/update + mapping + {body} 3-way, §3.6/§4.5.2). nil ⇒ the run does
// not pull comments (I-F fetch-only / dry-run). The comment leg runs AFTER the
// issue leg so a comment's parent issue mapping already exists (a comment whose
// parent is not yet pulled is skipped and picked up on a later run).
type CommentApplyFunc func(ctx context.Context, project store.ProjectRow, comments []CommentRemote) (ApplyResult, error)

// PushFunc drains ctx-ahead entities back onto the forge — Welle I-H
// (Pusher.PushProject). nil ⇒ no push (I-F/I-G / dry-run). allow() gates each
// content-POST against the token-scoped throttle. It runs AFTER both pull legs
// (§4.5.3: "on return the next run drains ctx-ahead via push").
type PushFunc func(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, allow func() bool) (PushResult, error)

// SyncStatus is the in-memory state of the current/last run for one project
// (forge-sync-status surface). DB-side history (last run row, conflict count) is
// merged by the handler.
type SyncStatus struct {
	ProjectID   string    `json:"project_id"`
	Running     bool      `json:"running"`
	DryRun      bool      `json:"dry_run"`
	StartedAt   time.Time `json:"started_at,omitzero"`
	FinishedAt  time.Time `json:"finished_at,omitzero"`
	Fetched     int       `json:"fetched"`     // issues fetched (PRs excluded)
	PRsSkipped  int       `json:"prs_skipped"` // pull_request items dropped (§6.1)
	Pages       int       `json:"pages"`
	Applied     int       `json:"applied"`      // I-G writes; 0 in I-F (no-op apply)
	Pushed      int       `json:"pushed"`       // I-H: entities written back to the forge
	PushSkipped int       `json:"push_skipped"` // I-H: entities the push left to the next run (another instance's push held them, wrote them since the listing, or a pull flagged them since; or a new one whose last create has no known outcome yet, issue #839)
	PullSkipped int       `json:"pull_skipped"` // I-G: fetched entities not written — older than the forge observation their mapping records, with content other than the recorded base (a WARN names each)
	PullFailed  int       `json:"pull_failed"`  // I-G: fetched entities the pull could not take in — unreadable, or refused by the database (a WARN names them, last_error the first); tried again by every run until they are
	PushFailed  int       `json:"push_failed"`  // I-H: entities the forge did not take — gone from the repository, or refused as sent (a WARN names each, last_error the first); the push went on behind them
	PushLeft    int       `json:"push_left"`    // I-H: entities still to be sent when the push ended early: the rate of its token was used up, there were more than one push lists, or an error ended it
	PushRefused int       `json:"push_refused"` // I-H: entities the forge refuses as they are, those of earlier runs among them; asked for again in turn, behind everything else
	PushWaiting int       `json:"push_waiting"` // I-H: new comments not sent because their issue is not at the forge or stands behind the push gate
	Conflicts   int       `json:"conflicts"`    // I-G pull + I-H push (truncated data-loss guard)
	Aborted     bool      `json:"aborted"`
	BackoffSet  bool      `json:"backoff_set"`
	RunID       string    `json:"run_id,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
	// advanced: a pull leg of this run saved a fetch cursor past the one it
	// started from (noteAdvanced); with Applied and Pushed it is what
	// truncated asks of a run a bound cut.
	advanced bool
	// firstRefused names the first of PullFailed, and refusedIssues are the
	// issues among them: a comment on one has no parent yet, and is no comment
	// on a pull request. nameless: one of them carried no number or id the
	// client could read (canPush).
	firstRefused  string
	firstUnsent   string   // the first of PushFailed
	unsent        []string // what the push says of PushLeft, PushRefused and PushWaiting
	refusedIssues map[int64]bool
	nameless      bool
	// release gives the mark of the running sync back (store.HoldProjectSync).
	release func()
	// ran is what the run goes to the forge with (failRun).
	ran store.SyncRunWith
}

// TenantStatusFn resolves the owning tenant's status for a scope; found=false ⇒
// no tenant (the fail-closed skip, §4.5.5). Bound to store.TenantStatusForScope.
type TenantStatusFn func(ctx context.Context, scope string) (status string, found bool, err error)

// IssuePolicyFn reports whether the issue type policy is resolvable for a scope
// (with digest.include=false, §6.4). reason is a human message for the refusal.
// Bound in server.go over the block-type registry.
type IssuePolicyFn func(ctx context.Context, scope string) (ok bool, reason string)

// SyncManager owns run-state and the gates. It is the ForgeController the manage
// handler consumes.
type SyncManager struct {
	pool          *pgxpool.Pool
	openBox       func() (*sealbox.Box, error)
	newForge      func(token string) Forge
	tenantStatus  TenantStatusFn
	issuePolicy   IssuePolicyFn
	applyIssues   IssueApplyFunc   // nil ⇒ I-F fetch-only no-op (I-G wires it)
	applyComments CommentApplyFunc // nil ⇒ no comment pull (I-G wires it)
	push          PushFunc         // nil ⇒ no push (I-H wires it)
	throttle      *Throttle        // token-scoped content-POST limiter (§6.1)
	clock         func() time.Time

	mu   sync.Mutex
	runs map[string]*SyncStatus

	// sem is the process-global concurrency semaphore (project.sync.max_concurrent,
	// §4.4): a buffered channel whose capacity is the slot count. nil ⇒ unlimited
	// (test wiring built via struct literal). Sized once at boot (NewSyncManager /
	// SetMaxConcurrent), before any sync starts — no resize race.
	sem chan struct{}

	// pageBound overrides maxPagesPerLeg (0 = the constant); tests only.
	pageBound int

	// runTimeout is the deadline of one sync run (SetRunTimeout; 0 =
	// defaultRunTimeout).
	runTimeout time.Duration
}

// NewSyncManager builds the manager with the production GitHub client factory and
// the sealbox from env. applyIssues is nil (I-F fetch-only) until I-G calls
// SetApplyIssues. tenantStatus/issuePolicy are the fail-closed gates.
func NewSyncManager(pool *pgxpool.Pool, tenantStatus TenantStatusFn, issuePolicy IssuePolicyFn) *SyncManager {
	return &SyncManager{
		pool:         pool,
		openBox:      sealbox.FromEnv,
		newForge:     NewGitHubClient,
		tenantStatus: tenantStatus,
		issuePolicy:  issuePolicy,
		throttle:     NewThrottle(),
		clock:        time.Now,
		runs:         make(map[string]*SyncStatus),
		sem:          make(chan struct{}, defaultMaxConcurrent),
	}
}

// SetMaxConcurrent sizes the process-global concurrency semaphore from config
// (project.sync.max_concurrent, §4.4). Call once at boot BEFORE serving (the
// SetApplyIssues happens-before pattern) — it replaces the channel, so it is not
// safe concurrent with a running sync. n<=0 falls back to the default.
func (m *SyncManager) SetMaxConcurrent(n int) {
	if n <= 0 {
		n = defaultMaxConcurrent
	}
	m.sem = make(chan struct{}, n)
}

// SetRunTimeout sets the deadline of one sync run from config
// (project.sync.run_timeout, issue #474); d <= 0 falls back to the default.
// Call once at boot, before serving, like SetMaxConcurrent.
func (m *SyncManager) SetRunTimeout(d time.Duration) {
	if d <= 0 {
		d = defaultRunTimeout
	}
	m.runTimeout = d
}

// runDeadline is the deadline of one sync run.
func (m *SyncManager) runDeadline() time.Duration {
	if m.runTimeout > 0 {
		return m.runTimeout
	}
	return defaultRunTimeout
}

// SetApplyIssues wires the I-G Pull-APPLY hook (idempotent; call once at boot).
func (m *SyncManager) SetApplyIssues(fn IssueApplyFunc) { m.applyIssues = fn }

// SetApplyComments wires the I-G comment Pull-APPLY hook (call once at boot).
func (m *SyncManager) SetApplyComments(fn CommentApplyFunc) { m.applyComments = fn }

// SetPush wires the I-H push pass (call once at boot).
func (m *SyncManager) SetPush(fn PushFunc) { m.push = fn }

// SetToken seals a PAT for the project and records its ref name (never the PAT,
// §5.4). The seal + the token_secret ref update commit in ONE transaction. The
// secret lives in the PROJECT scope so its AAD binds it to that scope.
//
// The token is for the forge target of project, the row the caller read: when
// a PATCH changed the target since (store.UpdateProject drops a token then),
// nothing is written and the answer is store.ErrForgeTargetChanged. The
// transaction takes its gates and the project row (store.LockForgeTarget)
// before the secret row, the order of every writer of the token
// (store.dropsForgeToken, store.DeleteProject). The secret and its audit row
// name the key that set the token (store.RequestActor). Before issue #619
// they named the key that had created the project: a set by another admin was
// recorded as the creator's, and once a tenant-delete had removed the
// creator's key the caller was refused as if its own were gone.
func (m *SyncManager) SetToken(ctx context.Context, project store.ProjectRow, plaintext string) error {
	if plaintext == "" {
		return fmt.Errorf("token is required")
	}
	box, err := m.openBox()
	if err != nil {
		return fmt.Errorf("secrets unavailable: %w", err)
	}
	name := store.ForgeTokenSecretName(project.ID) // per-project, in the PROJECT scope (§5.4); reveal-never
	nonce, ct, err := box.Seal(name, project.Scope, []byte(plaintext))
	if err != nil {
		return fmt.Errorf("seal token: %w", err)
	}
	return pgxdb.Write(ctx, m.pool, pgxdb.Stages{}, func(tx pgx.Tx) error {
		if err := store.LockForgeTarget(ctx, tx, project.ID, project.Forge); err != nil {
			return err
		}
		if _, err := store.PutSecret(ctx, tx, name, project.Scope, nonce, ct, 1, store.RequestActor(ctx)); err != nil {
			return fmt.Errorf("persist token: %w", err)
		}
		return store.SetProjectToken(ctx, tx, project.ID, name)
	})
}

// Status returns the in-memory run status for a project (copy). Missing = zero.
func (m *SyncManager) Status(projectID string) SyncStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.runs[projectID]; ok {
		return *st
	}
	return SyncStatus{ProjectID: projectID}
}

// StartSync runs the fail-closed gates synchronously (so the caller gets the
// refusal), then launches the fetch loop in a goroutine. It returns ErrSyncRunning
// on a second concurrent run of the SAME project (S7 409), ErrNoTenant /
// ErrTenantSuspended (S13) or ErrIssuePolicy (§6.4) when a gate refuses — in every
// refusal case ZERO wire calls have been made and no goroutine is launched.
func (m *SyncManager) StartSync(ctx context.Context, project store.ProjectRow, dryRun bool) (SyncStatus, error) {
	m.mu.Lock()
	if st, ok := m.runs[project.ID]; ok && st.Running {
		m.mu.Unlock()
		return SyncStatus{}, ErrSyncRunning
	}

	// Gate A — tenant (fail-closed, §4.5.5/S13). found=false ⇒ disable sync +
	// stamp last_error, NEVER proceed (would re-materialise blocks into an
	// owner-less scope). Held under the run-state lock so the disable is atomic
	// with the refusal. NO forge client exists yet ⇒ 0 wire calls.
	status, found, err := m.tenantStatus(ctx, project.Scope)
	if err != nil {
		m.mu.Unlock()
		return SyncStatus{}, err
	}
	if !found {
		m.mu.Unlock()
		off := false
		msg := ErrNoTenant.Error()
		_ = store.SetProjectSyncState(ctx, m.pool, project.ID, store.SyncStatePatch{
			SyncEnabled: &off, LastError: &msg, SyncStatus: strptr("error"),
		})
		return SyncStatus{}, ErrNoTenant
	}
	if status != "active" {
		m.mu.Unlock()
		return SyncStatus{}, ErrTenantSuspended
	}

	// Gate B — issue policy resolvable with digest.include=false (§6.4). 0 wire calls.
	if ok, reason := m.issuePolicy(ctx, project.Scope); !ok {
		m.mu.Unlock()
		return SyncStatus{}, fmt.Errorf("%w (%s)", ErrIssuePolicy, reason)
	}

	// Gate C — global concurrency semaphore (§4.4). The per-project single-flight
	// above stops a double-start of the SAME project (ErrSyncRunning); THIS bounds
	// the daemon-wide count so one tenant's 10k import cannot serialise every other
	// project/tenant. A full semaphore ⇒ ErrSyncSaturated (the handler answers 409 +
	// retry_after_s — a queue would be hidden state, sync is idempotently retriable).
	// Held under mu (a non-blocking try is instant); released in finish() 1:1.
	if m.sem != nil {
		select {
		case m.sem <- struct{}{}:
		default:
			m.mu.Unlock()
			return SyncStatus{}, ErrSyncSaturated
		}
	}

	st := &SyncStatus{ProjectID: project.ID, Running: true, DryRun: dryRun, StartedAt: m.clock()}
	m.runs[project.ID] = st
	m.mu.Unlock()

	release, err := store.HoldProjectSync(ctx, m.pool, project.ID)
	if err != nil {
		m.finish(project.ID, "", "start run: "+err.Error(), true, false)
		return SyncStatus{}, err
	}
	m.mu.Lock()
	st.release = release
	m.mu.Unlock()
	run, err := store.StartSyncRun(ctx, m.pool, project.ID)
	if err != nil {
		m.finish(project.ID, "", "start run: "+err.Error(), true, false)
		return SyncStatus{}, err
	}
	m.setRunID(project.ID, run.ID)

	go m.runSync(withStaleSeen(store.WithoutBlockBounds(store.WithoutRequestKey(context.WithoutCancel(ctx)))), project, dryRun, run.ID)
	return m.Status(project.ID), nil
}

// runSync is the background fetch loop. It never panics the process (§4.5.5
// recover), records the run row on exit, and treats every wire/rate-limit error
// as backoff — never a conflict.
//
// The run's work — the forge's reads, the applies, the push's listing and the
// start of each push section — runs under a deadline (project.sync.run_timeout,
// issue #474); the run's own bookkeeping does not: base carries no deadline,
// and the fetch cursor commits, the error and backoff stamp, the success
// stamp and the run row are written on it, so a run that meets its deadline
// leaves the cursor of its last applied page, a last_error that names the
// deadline, and a released slot, and the next run goes on from that cursor.
// A push write on the wire when the deadline passes is not cut: it runs to
// its answer (the forge client's own timeout bounds it) and its advance
// commits (Pusher.section, issue #474) — a cut PATCH may still land after
// the push lock went back, the class of a session that ends during the
// PATCH (issue #509). Before, a run had no deadline: a forge that answered
// each page just under the client's 30 s timeout held a sync slot for up to
// 1000 pages × 30 s per leg.
func (m *SyncManager) runSync(base context.Context, project store.ProjectRow, dryRun bool, runID string) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("forge: sync run panicked", "project", project.ID, "panic", r, "stack", string(debug.Stack()))
			m.finish(project.ID, runID, "panic during sync", true, false)
		}
	}()
	ctx, cancel := context.WithTimeout(base, m.runDeadline())
	defer cancel()
	if c, ok := m.setPendingHolds(ctx, project.ID); ok {
		project.SyncCursor = c
	}
	_, _, backoffN := readCursor(project.SyncCursor)
	// failed ends the run on err; a run its deadline cut is no failure at
	// the forge and ends as truncated. A rate limit is one, also where the last
	// write of the push was answered with it after the deadline: the time it
	// names is kept (issue #509).
	failed := func(err error) {
		var limited *RateLimitError
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && !errors.As(err, &limited) {
			if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
				// What failed besides the deadline is named nowhere else.
				slog.Warn("forge: a step of the sync run failed after its deadline passed", "project", project.ID, "error", err)
			}
			m.truncated(base, project, runID, backoffN, errRunDeadline(m.runDeadline()))
			return
		}
		m.handleWireError(base, project, runID, backoffN, err)
	}

	token, err := m.resolveToken(ctx, project)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			failed(err)
			return
		}
		m.finish(project.ID, runID, resolveFailure(err), true, false)
		return
	}
	repo, err := repoRefFromForge(project.Forge)
	if err != nil {
		m.configRefused(base, project, runID, backoffN, err)
		return
	}
	client := m.newForge(token)
	if project.SyncCursor, err = m.checkRepository(ctx, project, client, repo, dryRun); err != nil {
		failed(err)
		return
	}
	etag, since, _ := readCursor(project.SyncCursor)

	// Issue leg: fetch + 3-way apply per page, committing the etag/since cursor
	// AFTER each successful page apply (I-G — I-F left the durable advance to us).
	// A wire OR apply error backs off with the cursor UN-advanced (resume re-fetches
	// from the last committed page, re-applies idempotently — no skip).
	//
	// A leg that met the page bound (errPageBound) read its share and committed
	// its cursor; nothing failed at the forge. The comment leg still runs after
	// a bounded issue leg, the push does not — a push after an incomplete pull
	// could send a local edit over a newer forge version the pull has not
	// reached yet — and the run ends with the bound in last_error (#474).
	var bounded error
	if err := m.pullIssues(ctx, project, client, repo, dryRun, etag, since); err != nil {
		switch {
		case errors.Is(err, ErrNotModified):
			// 304 on the FIRST issue page: nothing changed ⇒ issue cursor untouched.
			// Comments may still have changed, so fall through to the comment leg.
		case errors.Is(err, errPageBound):
			bounded = err
		default:
			failed(err)
			return
		}
	}

	// Comment leg (I-G): only when the hook is wired and this is not a dry run.
	if m.applyComments != nil && !dryRun {
		cEtag, cSince := readCommentCursor(project.SyncCursor)
		if err := m.pullComments(ctx, project, client, repo, cEtag, cSince, bounded == nil); err != nil && !errors.Is(err, ErrNotModified) {
			if !errors.Is(err, errPageBound) {
				failed(err)
				return
			}
			bounded = err
		}
	}
	if bounded != nil {
		m.truncated(base, project, runID, backoffN, bounded)
		return
	}

	if !dryRun && token != "" && m.canPush(project) {
		if err := m.pushLeg(ctx, project, client, repo, token); err != nil {
			failed(err)
			return
		}
	}

	m.succeed(base, project, runID)
}

// pushLeg (I-H) drains ctx-ahead entities back onto the forge (§4.5.3). Gated
// by push_enabled (§5.6, fail-closed) AND a resolved token (a write needs auth
// — no token ⇒ 0 wire writes). The throttle is keyed on the CREDENTIAL (forge
// kind + PAT hash), so repos sharing one PAT share the content-POST bucket
// (§6.1). A push wire error backs off like a pull; a dry bucket just stops the
// pass (batch-wise, the rest drain next run). The counts of a failed pass go
// into the run's status too: its writes happened (issue #509).
func (m *SyncManager) pushLeg(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, token string) error {
	key := pushThrottleKey(project.Forge, token)
	pres, err := m.push(ctx, project, client, repo, func() bool { return m.throttle.Allow(key) })
	m.mu.Lock()
	defer m.mu.Unlock()
	if st := m.runs[project.ID]; st != nil {
		st.Pushed += pres.Pushed
		st.PushSkipped += pres.Skipped
		st.PushFailed, st.firstUnsent = pres.Failed, pres.firstFailed
		st.PushLeft, st.PushRefused, st.PushWaiting, st.unsent = pres.Left, pres.Refused, pres.Waiting, pres.said
		st.Conflicts += pres.Conflicts
	}
	return err
}

// succeed ends a run whose legs are done — also where the deadline passed while
// the push's last write was on the wire: the write is let finish
// (Pusher.section) and the pass had nothing left, so the deadline cut nothing
// (issue #474). Backoff/error are cleared and last_sync_at stamped; backoff_n
// reset. The etag/since fetch cursors were advanced per page inside the legs (I-F
// with applyIssues==nil advances nothing — no apply happened).
//
// Entities the pull could not take in or the push left unsent stand in
// last_error, with sync_status error: everything else is in sync, so there is
// nothing to back off from. The next run that leaves none ends without one.
func (m *SyncManager) succeed(ctx context.Context, project store.ProjectRow, runID string) {
	state := store.SyncStatePatch{SyncStatus: strptr("idle"), ClearError: true, ClearBackoff: true, SetLastSync: true}
	cur := decodeCursor(project.SyncCursor)
	refused := m.refusedText(project.ID, !cur.UnwrittenIssues.IsZero() || !cur.UnwrittenComments.IsZero())
	if refused != "" {
		state.SyncStatus, state.ClearError, state.LastError = strptr("error"), false, &refused
	}
	_ = store.SetProjectSyncState(ctx, m.pool, project.ID, state)
	_ = store.MergeProjectSyncCursor(ctx, m.pool, project.ID, json.RawMessage(`{"backoff_n":0}`))
	m.finish(project.ID, runID, refused, false, false)
}

// setPendingHolds sets the holds push advances marked as pending and no
// hold write set (store.AdvancePushBase: the write failed, or the process
// ended before it; issue #509), before the run reads its cursor, and
// answers the project's sync_cursor with them (ok=false: none set, the run
// reads the cursor it started with). The check reads the project's flagged
// mapping rows over the partial index idx_sync_map_conflict; the holds are
// written under the project row, then the mapping rows, in one transaction
// that drops the marks. A failure is logged and the run goes on: the marks
// stay for the next run.
func (m *SyncManager) setPendingHolds(ctx context.Context, projectID string) (json.RawMessage, bool) {
	if has, err := store.HasPendingHolds(ctx, m.pool, projectID); err != nil || !has {
		if err != nil {
			slog.Warn("forge: reading the pending holds failed; the next run sets them", "project", projectID, "error", err)
		}
		return nil, false
	}
	var cur json.RawMessage
	err := pgxdb.Write(ctx, m.pool, pgxdb.Stages{Begin: "forge: pending holds begin", Commit: "forge: pending holds commit"}, func(tx pgx.Tx) error {
		ok, err := store.LockProjectForCursor(ctx, tx, projectID)
		if err != nil || !ok {
			return err
		}
		holds, err := store.LockPendingHolds(ctx, tx, projectID)
		if err != nil {
			return err
		}
		at := map[string]time.Time{}
		ids := make([]string, 0, len(holds))
		for _, h := range holds {
			leg := legOf(h.EntityKind)
			if a, seen := at[leg]; !seen || h.At.Before(a) {
				at[leg] = h.At
			}
			ids = append(ids, h.BlockID)
		}
		for leg, a := range at {
			if err := store.HoldFetchCursor(ctx, tx, projectID, leg, a); err != nil {
				return err
			}
		}
		if err := store.DropPendingHolds(ctx, tx, ids); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT sync_cursor FROM context_projects WHERE id = $1::uuid`, projectID).Scan(&cur)
	})
	if err != nil {
		slog.Warn("forge: setting the pending holds failed; the next run sets them", "project", projectID, "error", err)
		return nil, false
	}
	return cur, cur != nil
}

// pullIssues runs the issue fetch loop: each page is 3-way applied, then the
// etag/since cursor is durably committed (only when a real apply hook is wired and
// not a dry run — I-F's no-op advances nothing, §7 boundary). A 304 on the first
// page returns ErrNotModified (clean, cursor untouched); any other error aborts
// the leg with the cursor at its last committed page.
func (m *SyncManager) pullIssues(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, dryRun bool, etag string, since time.Time) error {
	page, err := client.ListIssuesSince(ctx, repo, since, etag)
	if err != nil {
		return err
	}
	firstETag := page.ETag
	hold := readHold(project.SyncCursor, "issues")
	cur := decodeCursor(project.SyncCursor)
	un := unwritten{leg: "issues", at: cur.UnwrittenIssues, unnamed: cur.UnnamedIssues}
	var maxSeen, relist time.Time
	seen := map[string]bool{}
	for n := 1; ; n++ {
		if m.applyIssues != nil && !dryRun {
			if err := m.settleListed(ctx, project, client, repo, entityKindIssue, markedIn(page.Issues, nil, page.Unread)); err != nil {
				return err
			}
		}
		res, err := m.applyPage(ctx, project, dryRun, page, later(since, maxSeen))
		if err != nil {
			return err // cursor NOT advanced for this page (commit is below the apply)
		}
		m.addPageStats(project.ID, page)
		if m.applyIssues != nil && !dryRun {
			if mu := maxIssueUpdated(page); mu.After(maxSeen) {
				maxSeen = mu
			}
			// The pull requests the client dropped count too: a page of pull
			// requests only must move since, or a bounded run that ends inside
			// such a prefix leaves the cursor where it was for good (#474).
			if page.Listed.After(maxSeen) {
				maxSeen = page.Listed
			}
			relist = relistAt(relist, res.Relist)
			un.note(res.refused)
			if at := un.listed(maxSeen, since); !at.IsZero() {
				etag, at := legCursor(firstETag, n, page.NextURL, at, un.hold(relist, page.NextURL))
				m.commitFetchCursor(ctx, project.ID, "issues", etag, at, hold, page.NextURL == "", un.cursor(nil, page.NextURL))
				m.noteAdvanced(project.ID, since, at)
			}
		}
		if page.NextURL == "" {
			return nil
		}
		if err := nextPageAllowed(seen, page.NextURL, n, m.legBound()); err != nil {
			return err
		}
		if page, err = client.ListIssuesPage(ctx, page.NextURL); err != nil {
			return err
		}
	}
}

// pullComments runs the comment fetch loop (I-G): each page is 3-way applied over
// the {body} projection, then the comment etag/since cursor is committed per page.
//
// issuesDone says that this run's issue leg read the listing to its end (or
// was answered 304); after a leg that stopped at its page bound, an orphan
// comment's parent may be an issue the leg has not reached yet (holdOrphans).
func (m *SyncManager) pullComments(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, etag string, since time.Time, issuesDone bool) error {
	page, err := client.ListCommentsSince(ctx, repo, since, etag)
	if err != nil {
		return err
	}
	firstETag := page.ETag
	hold := readHold(project.SyncCursor, "comments")
	cur := decodeCursor(project.SyncCursor)
	orphans := orphanHolds{until: cur.OrphansUntil, maxIssue: -1, issuesDone: issuesDone}
	un := unwritten{leg: "comments", at: cur.UnwrittenComments, unnamed: cur.UnnamedComments}
	var maxSeen, relist time.Time
	seen := map[string]bool{}
	for n := 1; ; n++ {
		if err := m.settleListed(ctx, project, client, repo, entityKindComment, markedIn(nil, page.Comments, page.Unread)); err != nil {
			return err
		}
		res, err := m.applyComments(ctx, project, page.Comments)
		err = m.addUnread(ctx, project.ID, entityKindComment, page.Unread, later(since, maxSeen), &res, err)
		m.addApplied(project.ID, res) // a failed page's committed writes count too (issue #509)
		if err != nil {
			return err
		}
		if mu := maxCommentUpdated(page); mu.After(maxSeen) {
			maxSeen = mu
		}
		un.note(res.refused)
		at, err := m.holdOrphans(ctx, project.ID, &orphans, m.withoutRefusedParent(project.ID, &un, !cur.UnwrittenIssues.IsZero(), res.orphans))
		if err != nil {
			return err
		}
		relist = relistAt(relistAt(relist, res.Relist), at)
		if at := un.listed(maxSeen, since); !at.IsZero() {
			var top map[string]time.Time
			if !maxSeen.IsZero() {
				top = orphansUntil(maxSeen, page.NextURL != "")
			}
			etag, at := legCursor(firstETag, n, page.NextURL, at, un.hold(relist, page.NextURL))
			m.commitFetchCursor(ctx, project.ID, "comments", etag, at, hold, page.NextURL == "", un.cursor(top, page.NextURL))
			m.noteAdvanced(project.ID, since, at)
		}
		if page.NextURL == "" {
			return nil
		}
		if err := nextPageAllowed(seen, page.NextURL, n, m.legBound()); err != nil {
			return err
		}
		if page, err = client.ListCommentsPage(ctx, page.NextURL); err != nil {
			return err
		}
	}
}

// maxPagesPerLeg bounds the pages one leg reads in one run (#474): 100 000
// items at GitHub's 100 per page. A full first pull of the largest public
// repositories is a few thousand issue pages (the issue listing returns pull
// requests too; microsoft/vscode is past number 349 000) and far more comment
// pages. Each page applied commits the since cursor, so the next run starts
// where the bound stopped this one; 1000 requests are a fifth of a token's
// hourly 5000 at GitHub. A forge that names a new page forever is stopped
// after them instead of holding a sync slot for good; the run's deadline
// (project.sync.run_timeout) bounds a forge that answers each page slowly.
const maxPagesPerLeg = 1000

var (
	errPageBound = &configError{fmt.Sprintf("forge: a sync leg read %d pages in one run and stopped; the next sync continues where it stopped", maxPagesPerLeg)}
	errNextCycle = &configError{"forge: the forge's next-page links run in a cycle; the pull stopped there"}
)

// errRunDeadline is the end of a run that met its deadline d (runSync, issue
// #474): fixed text and a duration, so sanitizeErr hands it to last_error.
func errRunDeadline(d time.Duration) error {
	return &configError{fmt.Sprintf("forge: the sync run reached its deadline of %s (project.sync.run_timeout) and stopped; the next sync continues where it stopped", d)}
}

// legBound is the page bound of one leg: maxPagesPerLeg unless a test set
// pageBound.
func (m *SyncManager) legBound() int {
	if m.pageBound > 0 {
		return m.pageBound
	}
	return maxPagesPerLeg
}

// nextPageAllowed admits the next page of a leg after its page n: not past
// the bound, and not a page the leg already requested in this run (a ring of
// next links over several pages; a link to the page itself nextOnOrigin
// refuses already). seen holds the next URLs requested so far.
func nextPageAllowed(seen map[string]bool, next string, n, bound int) error {
	if n >= bound {
		return errPageBound
	}
	if seen[next] {
		return errNextCycle
	}
	seen[next] = true
	return nil
}

// legETag is the ETag a leg's cursor carries after its page n: the first
// page's when that page was the whole listing (n == 1, no next page), ""
// otherwise. The next run sends it as If-None-Match for its first page, and a
// 304 ends the leg as unchanged — true only when the first page is all there
// is. Saved after page 1 of a longer listing, it answered 304 for a retry
// whose since had not moved (a failed page 2, more issues than a page on one
// updated_at) and for a run where only a later page had changed: the pages
// after the first were never read, and the 304 cleared the error (#474).
func legETag(first string, n int, next string) string {
	if n == 1 && next == "" {
		return first
	}
	return ""
}

// legCursor is the cursor a leg saves after its page n: since the newest
// updated_at the leg has seen in this run (maxSeen) and the ETag legETag
// names — unless an apply of this run's pages flagged an entity anew or
// left a version it could not order (relist, the earliest such stamp,
// ApplyResult.Relist; issue #509). Then since goes no further than relist
// and no ETag is saved, for the page that found it and every later page of
// the leg: the next run lists the entity again (since is inclusive) instead
// of a 304 or a since past it, and the pull decides on it — a flag a push's
// advance kept, over a remote edit the flagging run fetched, is pulled where
// block and base hold the pushed version. With since at the newest stamp of
// the page, a later issue on the same listing moved it past the entity, and
// with the listing's ETag the next run's first page answered 304 while
// nothing else changed: the entity stayed flagged, its forge version
// unpulled, and only a new flag over a later remote edit listed it again.
//
// Only the run that flags anew or finds the disorder holds the cursor: a
// mapping flagged already is decided on the read and holds nothing, so the
// run after the flagging one lists the entities from relist on once — the
// cost of the rule — and saves the cursor as before. The listing is
// ascending by updated_at, so relist is never below the since the run asked
// with, and the cursor of an earlier page is never above it — unless an earlier
// run passed an entity it could not take in (unwritten), which the last page
// turns back to.
func legCursor(first string, n int, next string, maxSeen, relist time.Time) (string, time.Time) {
	if relist.IsZero() {
		return legETag(first, n, next), maxSeen
	}
	if relist.Before(maxSeen) {
		return "", relist
	}
	return "", maxSeen
}

// commitFetchCursor durably advances the etag/since fetch cursor for one leg
// (leg = "issues" | "comments") after a successful page apply; backoff_n and
// the other leg survive. hold is the nonce of the leg's hold in the cursor
// this run started from ("" for none) and last says the leg read its last
// page: a hold a resolution or a stamp reset set (store.HoldFetchCursor,
// issue #509) keeps a run that did not read it from saving a since past
// hold.at or an ETag, and goes once a run that read it read the leg to its
// end (store.CommitFetchCursor). The commit is the run's bookkeeping and runs
// outside the run's deadline (runSync, issue #474): a page applied just
// before the deadline keeps its cursor.
func (m *SyncManager) commitFetchCursor(ctx context.Context, projectID, leg, etag string, since time.Time, hold string, last bool, extra json.RawMessage) {
	_ = store.CommitFetchCursor(context.WithoutCancel(ctx), m.pool, projectID, leg, etag, since, hold, last, extra)
}

// orphanHolds is the comment leg's account of comments whose parent issue
// has no mapping (issue #509): until, the newest comment stamp the previous
// run's comment leg listed (sync_cursor.orphans_until, beside the legs);
// maxIssue, the highest issue number the project maps (-1 until read);
// issuesDone, whether this run's issue leg read its listing to the end.
type orphanHolds struct {
	until      time.Time
	maxIssue   int64
	issuesDone bool
}

// orphansUntil is the cursor key, beside the legs, that records up to where
// the leg listed every comment so far in this run: a comment at or before
// it was listed by this run, so a later run knows it held it already if it
// was an orphan (holdOrphans). After the leg's last page that is maxSeen,
// the newest comment stamp it listed; after a page with a next page it lies
// just before maxSeen (more): GitHub stamps whole seconds, and the comments
// of maxSeen's second can go on on the next page, which a leg that stops
// there — its page bound, the run's deadline, the process's end — has not
// listed. With maxSeen there, an orphan on that next page in that second
// counted as held, the next run moved the cursor past it without holding
// it, and once its parent issue was mapped no run listed it again (P7 of
// PR #529). One timestamp, written with each page's cursor (issue #474):
// the list of held comment ids it replaces was written again after every
// comment page and carried in every later cursor commit — in a bounded
// catch-up of 1000 pages of 100 orphans 0.9 MB of JSON, about 240 MB of WAL
// and 20–28 s of database time per run.
func orphansUntil(maxSeen time.Time, more bool) map[string]time.Time {
	until := maxSeen.UTC()
	if more {
		until = until.Add(-time.Nanosecond)
	}
	return map[string]time.Time{"orphans_until": until}
}

// unwritten is a leg's account of the entities the pull could not take in: at,
// the earliest forge stamp among them, zero for none. The next listing of the
// leg starts there, so they are tried again until they are written — once this
// one is read to its end. Before that at stands in the cursor beside the legs,
// and since goes on: held at the entity from its page on, a listing longer than
// one run reads (maxPagesPerLeg, the run's deadline) would start there in every
// run and never end. unnamed is at of those without a number or id alone: the
// runs that read the rest of the listing do not push either (canPush).
type unwritten struct {
	leg         string
	at, unnamed time.Time
}

func (u *unwritten) note(refused []refusedEntity) {
	for _, r := range refused {
		if u.at = relistAt(u.at, r.at); r.id <= 0 {
			u.unnamed = relistAt(u.unnamed, r.at)
		}
	}
}

// listed is how far the leg has read: maxSeen, the newest stamp it saw, or since,
// where it began, when it saw none and has at to turn back to. The forge can have
// lost everything behind since, and with no cursor saved the leg would begin
// there for good.
func (u *unwritten) listed(maxSeen, since time.Time) time.Time {
	if maxSeen.IsZero() && !u.at.IsZero() {
		return since
	}
	return maxSeen
}

// later is the later of two stamps.
func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// hold is the stamp the cursor saved after a page goes no further than: relist,
// and on the last page at.
func (u *unwritten) hold(relist time.Time, next string) time.Time {
	if next == "" {
		return relistAt(relist, u.at)
	}
	return relist
}

// cursor is top with at and unnamed while the listing goes on, and with neither
// after its last page: since holds at then.
func (u *unwritten) cursor(top map[string]time.Time, next string) json.RawMessage {
	for key, at := range map[string]time.Time{"unwritten_" + u.leg: u.at, "unnamed_" + u.leg: u.unnamed} {
		if at.IsZero() {
			continue
		}
		if top == nil {
			top = map[string]time.Time{}
		}
		if top[key] = at.UTC(); next == "" {
			top[key] = time.Time{}
		}
	}
	if top == nil {
		return nil
	}
	b, _ := json.Marshal(top)
	return b
}

// withoutRefusedParent takes the comments on an issue this run could not take in
// out of orphans and into un: they come with the issue. Which issues these are is
// not known where an earlier run passed them and its listing still goes on
// (earlier), nor of an entry without a number it could read: then each comment
// may be on one.
func (m *SyncManager) withoutRefusedParent(projectID string, un *unwritten, earlier bool, orphans []orphanComment) []orphanComment {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.runs[projectID]
	return slices.DeleteFunc(orphans, func(c orphanComment) bool {
		of := earlier || st != nil && (st.refusedIssues[c.parent] || st.refusedIssues[0])
		if of {
			un.at = relistAt(un.at, c.at)
		}
		return of
	})
}

// holdOrphans answers the earliest stamp of the orphan comments the leg
// holds its cursor for (zero for none), so the next run lists them again:
//
//   - every orphan while this run's issue leg stopped at its page bound —
//     the listing is ascending by updated_at, not by number, so the parent
//     may be any issue the leg has not reached yet;
//   - after an issue leg that read its listing to the end, an orphan whose
//     parent number lies above every issue number the project maps and that
//     the previous run did not list (its stamp lies after the newest one
//     that run's comment leg listed, orphansUntil): an issue the forge
//     created after this run's issue leg listed, whose comment the comment
//     leg lists already. The next run's issue leg lists that issue (it was
//     created after the listing) and its comment leg lists the comment
//     again.
//
// An orphan the previous run listed — and held, if it was an orphan then —
// or one on an issue or pull request at or below the newest mapped issue,
// is not held after a complete issue leg: the forge listed every issue
// updated since the leg's cursor and none of them is its parent — a pull
// request (the issue listing drops those, so its parent is never mapped)
// or an issue the listing does not carry. A comment on a pull request so
// holds the cursor once after a complete issue leg (once more after an
// edit, which moves its stamp), and on every run of a catch-up whose issue
// leg stops at the bound — never beyond it. Before, the comment cursor
// moved past an orphan on an issue the bounded leg had not reached when
// the parent's number was below the newest mapped one, or when the
// previous run had held it, and the comment was not listed again until it
// was edited (issue #509).
func (m *SyncManager) holdOrphans(ctx context.Context, projectID string, o *orphanHolds, page []orphanComment) (time.Time, error) {
	var at time.Time
	for _, c := range page {
		if o.issuesDone {
			if !c.at.After(o.until) {
				continue
			}
			if o.maxIssue < 0 {
				mx, err := store.MaxMappedForgeID(ctx, m.pool, projectID, entityKindIssue)
				if err != nil {
					return time.Time{}, err
				}
				o.maxIssue = mx
			}
			if c.parent <= o.maxIssue {
				continue
			}
		}
		at = relistAt(at, c.at)
	}
	return at, nil
}

// maxIssueUpdated / maxCommentUpdated return the newest updated_at of a page — the
// since boundary to commit (GitHub returns items updated at/after `since`, so a
// resume re-fetches the boundary item, applied idempotently). Zero when empty.
func maxIssueUpdated(page IssuePage) time.Time {
	var mx time.Time
	for _, iss := range page.Issues {
		if iss.UpdatedAt.After(mx) {
			mx = iss.UpdatedAt
		}
	}
	return mx
}

func maxCommentUpdated(page CommentPage) time.Time {
	var mx time.Time
	for _, c := range page.Comments {
		if c.UpdatedAt.After(mx) {
			mx = c.UpdatedAt
		}
	}
	return mx
}

// applyPage streams one page to the Pull-APPLY hook (I-G). On I-F (nil hook) it is
// a no-op — the page is fetched and counted, nothing is written. dryRun also skips
// apply (fetch-only preview). before is where the listing stood before the page
// (addUnread).
func (m *SyncManager) applyPage(ctx context.Context, project store.ProjectRow, dryRun bool, page IssuePage, before time.Time) (ApplyResult, error) {
	if m.applyIssues == nil || dryRun {
		return ApplyResult{}, nil
	}
	res, err := m.applyIssues(ctx, project, page.Issues)
	err = m.addUnread(ctx, project.ID, entityKindIssue, page.Unread, before, &res, err)
	m.addApplied(project.ID, res) // a failed page's committed writes count too (issue #509)
	return res, err
}

// addUnread adds the entries of a page the client could not read to what its
// apply did, err of the apply first. One that is mapped goes behind the push
// gate, as an entity whose new version the database refuses does
// (Applier.holdRefused): a local change would be pushed over a version nobody
// has seen. An entry without a number can be any of them: the run does not push
// (canPush). An entry without a stamp stands where the listing was before its
// page, at the start of all when it had none.
func (m *SyncManager) addUnread(ctx context.Context, projectID, kind string, unread []refusedEntity, before time.Time, res *ApplyResult, err error) error {
	if err != nil {
		return err
	}
	var ids []int64
	for i, r := range unread {
		if r.at.IsZero() {
			unread[i].at = before
			if before.IsZero() {
				unread[i].at = time.Unix(0, 0)
			}
		}
		if r.id > 0 { // 0 is a local draft's
			ids = append(ids, r.id)
		}
	}
	maps, err := store.GetSyncMapsByForge(ctx, m.pool, projectID, kind, ids)
	if err != nil {
		return err
	}
	for _, r := range unread {
		if sm, mapped := maps[r.id]; mapped {
			if err := store.GateSyncMap(ctx, m.pool, sm.BlockID, "", &r.at); err != nil {
				return err
			}
		}
	}
	res.refused = append(res.refused, unread...)
	return nil
}

// addApplied adds what an apply of a page did to the run's status — also
// for a page that failed midway: the issues before the failure committed
// (each applies in its own transaction), and a failed run's status names
// them, its skips included (issue #509). The entities it could not take in are
// named in one line a page.
func (m *SyncManager) addApplied(projectID string, res ApplyResult) {
	names := make([]string, len(res.refused))
	for i, r := range res.refused {
		names[i] = r.String()
	}
	m.mu.Lock()
	if st := m.runs[projectID]; st != nil {
		st.Applied += res.Applied
		st.Conflicts += res.Conflicts
		st.PullSkipped += res.Skipped
		st.PullFailed += len(names)
		if st.firstRefused == "" && len(names) > 0 {
			st.firstRefused = names[0]
		}
		for _, r := range res.refused {
			st.nameless = st.nameless || r.id <= 0
			if r.kind == entityKindIssue {
				if st.refusedIssues == nil {
					st.refusedIssues = map[int64]bool{}
				}
				st.refusedIssues[r.id] = true
			}
		}
	}
	m.mu.Unlock()
	if len(names) > 0 {
		slog.Warn("forge: the pull could not take in some of a page's entities; the others were pulled, and every sync tries these again",
			"project", projectID, "entities", names, "first_error", res.refused[0].err)
	}
}

// canPush says whether a run of project pushes: where that is wired and
// switched on, and every entity the pull could not take in is known, in this run
// and in the earlier ones of a listing it goes on with (unwritten.unnamed), so
// that the push leaves it alone (addUnread).
func (m *SyncManager) canPush(project store.ProjectRow) bool {
	cur := decodeCursor(project.SyncCursor)
	if m.push == nil || !project.PushEnabled || !cur.UnnamedIssues.IsZero() || !cur.UnnamedComments.IsZero() {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.runs[project.ID]
	return st == nil || !st.nameless
}

// refusedText is the run's last_error for the entities the pull could not take
// in, those the forge did not take from the push and those it left unsent
// (Pusher.countLeft), "" for none. earlier says
// that the run went on with a listing an earlier one left at such an entity
// (unwritten), which it did not see itself.
func (m *SyncManager) refusedText(projectID string, earlier bool) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.runs[projectID]
	var said []string
	switch {
	case st != nil && st.PullFailed > 0:
		said = append(said, fmt.Sprintf("forge: the pull could not take in %d of the forge's issues and comments, the first: %s; the others were pulled, and every sync tries these again (the log names them with the reason)", st.PullFailed, st.firstRefused))
	case earlier:
		said = append(said, "forge: an earlier sync could not take in some of the forge's issues and comments; the others were pulled, and the next sync tries these again")
	}
	if st != nil && st.PushFailed > 0 {
		said = append(said, fmt.Sprintf("forge: the forge did not take %d of the pushed issues and comments, the first: %s; the push went on behind them (one the repository no longer holds is listed as gated and not sent again, and a new comment waits with its issue: archive its block, or keep the local version once it is back; the log names each with the reason)", st.PushFailed, st.firstUnsent))
	}
	if st != nil {
		said = append(said, st.unsent...)
	}
	return strings.Join(said, "; ")
}

// noteAdvanced records that a leg saved a fetch cursor at past since, the
// one the run started the leg from (truncated).
func (m *SyncManager) noteAdvanced(projectID string, since, at time.Time) {
	if !at.After(since) {
		return
	}
	m.mu.Lock()
	if st := m.runs[projectID]; st != nil {
		st.advanced = true
	}
	m.mu.Unlock()
}

// truncated ends a run that a bound cut — a leg's page bound (errPageBound)
// or the run's deadline (errRunDeadline) — before its work was done (issue
// #474). Neither is a failure at the forge: last_error names the bound and
// sync_status is error, as before, and the next run goes on from the saved
// cursor. A run that moved on — a leg saved a fetch cursor past where it
// started, or an entity was applied or pushed — sets backoff_n to 0 and
// clears backoff_until, as a success does: the forge answered. One that did
// not ends as a wire error does (handleWireError, the backoff grows): a
// forge that answers nothing, or no page within the deadline, is not
// started against back to back by a caller that reads the backoff. Before,
// every such run went through handleWireError: a first sync that needs
// several runs stood at backoff_n 6 and a backoff of 32 min when it was
// done, although every run moved on.
func (m *SyncManager) truncated(ctx context.Context, project store.ProjectRow, runID string, backoffN int, err error) {
	m.mu.Lock()
	st := m.runs[project.ID]
	advanced := st != nil && (st.advanced || st.Applied > 0 || st.Pushed > 0)
	m.mu.Unlock()
	if !advanced {
		m.handleWireError(ctx, project, runID, backoffN, err)
		return
	}
	m.endAnswered(ctx, project.ID, runID, sanitizeErr(err))
}

// endAnswered ends a run that did not finish, but whose forge answered: its
// text stands on the project, and there is nothing to back off from.
func (m *SyncManager) endAnswered(ctx context.Context, projectID, runID, msg string) {
	_ = store.SetProjectSyncState(ctx, m.pool, projectID, store.SyncStatePatch{
		SyncStatus: strptr("error"), LastError: &msg, ClearBackoff: true,
	})
	_ = store.MergeProjectSyncCursor(ctx, m.pool, projectID, json.RawMessage(`{"backoff_n":0}`))
	m.finish(projectID, runID, msg, true, false)
}

// handleWireError stamps backoff_until (Retry-After if the forge gave one, else
// exponential cap 1h) + last_error, bumps backoff_n, and finishes the run as a
// clean abort (NEVER a conflict, §4.5.3). A write the forge refuses for the
// token or the repository (a 4xx, a redirect) is an answer: the pull ran before
// it, and a backoff would hold back the pulls of the webhook inbox for a push
// that only somebody's change of the token or the repository can mend (issue
// #509).
func (m *SyncManager) handleWireError(ctx context.Context, project store.ProjectRow, runID string, backoffN int, err error) {
	if writeRefused(err) {
		m.endAnswered(ctx, project.ID, runID, sanitizeErr(err))
		return
	}
	var rl *RateLimitError
	var until time.Time
	switch {
	case errors.As(err, &rl) && rl.RetryAfter > 0:
		until = m.clock().Add(rl.RetryAfter)
	default:
		until = m.clock().Add(expBackoff(backoffN))
	}
	m.failRun(ctx, project, runID, backoffN, sanitizeErr(err), until)
}

// configRefused ends a run whose stored forge config the run refuses
// (repoRefFromForge: the project API's check, a key in two spellings, no
// owner or repo, another kind) before its first request, the way a failed
// request ends one: the project reads sync_status error with the refusal in
// last_error — what GET /api/project/{id}/sync answers at the top and the
// CLI prints — backoff_until is stamped after the same exponential schedule
// and backoff_n grows. Before, such a run wrote its text to the run only, and
// the project kept the state of its last run (review of PR #610); a row with
// an http api_base had shown its error on the project, through the request
// that went out over plain http first. The text is the refusal's own: fixed
// text that carries nothing of the value. sanitizeErr would read "sync wire
// error" for the refusals that are no configError (no owner or repo, an
// unreadable config). A PATCH that sets forge right lets the next run clear
// the state, as a run that syncs does.
func (m *SyncManager) configRefused(ctx context.Context, project store.ProjectRow, runID string, backoffN int, err error) {
	m.failRun(ctx, project, runID, backoffN, err.Error(), m.clock().Add(expBackoff(backoffN)))
}

// failRun stamps a run that failed on the project — sync_status error, msg in
// last_error, backoff_until, backoff_n one more — and finishes it as a clean
// abort with the backoff set. The backoff is that of the forge the run went to
// and of the token it had: a PATCH of forge or another token meanwhile ended it,
// and this run sets none on what the project has now (store.FailProjectSync,
// issues #509 and #839).
func (m *SyncManager) failRun(ctx context.Context, project store.ProjectRow, runID string, backoffN int, msg string, until time.Time) {
	var ran store.SyncRunWith
	m.mu.Lock()
	if st := m.runs[project.ID]; st != nil {
		ran = st.ran
	}
	m.mu.Unlock()
	ran.Forge = project.Forge
	held, err := store.FailProjectSync(ctx, m.pool, project.ID, ran, msg, until, backoffN+1)
	if err != nil {
		slog.Warn("forge: the failed sync run is not recorded on its project", "project", project.ID, "error", err)
	}
	m.finish(project.ID, runID, msg, true, held)
}

// expBackoff = min(base * 2^n, cap). n is the count of prior consecutive failures.
func expBackoff(n int) time.Duration {
	d := backoffBase
	for i := 0; i < n && d < backoffCap; i++ {
		d *= 2
	}
	if d > backoffCap {
		d = backoffCap
	}
	return d
}

// ── run-state helpers ────────────────────────────────────────────────────────.

func (m *SyncManager) setRunID(projectID, runID string) {
	m.mu.Lock()
	if st := m.runs[projectID]; st != nil {
		st.RunID = runID
	}
	m.mu.Unlock()
}

func (m *SyncManager) addPageStats(projectID string, page IssuePage) {
	m.mu.Lock()
	if st := m.runs[projectID]; st != nil {
		st.Fetched += len(page.Issues)
		st.PRsSkipped += page.PRsSkipped
		st.Pages++
	}
	m.mu.Unlock()
}

// finish ends a run: its row, then its mark (store.HoldProjectSync), then its
// concurrency slot, and only then the state its callers read as done
// (Status, a second StartSync). A caller that sees the run done finds nothing
// of it left: a PATCH with forge_history is not refused over it, and the next
// run gets its slot. Before, the run read as done first, and for the round
// trips of the row and the mark such a PATCH answered 409 (issue #619).
func (m *SyncManager) finish(projectID, runID, errMsg string, aborted, backoffSet bool) {
	m.mu.Lock()
	var ended SyncStatus
	st := m.runs[projectID]
	if st != nil {
		ended = *st
		st.release = nil
	}
	m.mu.Unlock()

	if runID != "" {
		dbStatus := "done"
		if aborted || errMsg != "" {
			dbStatus = "error"
		}
		stats, _ := json.Marshal(map[string]int{
			"fetched": ended.Fetched, "prs_skipped": ended.PRsSkipped,
			"pages": ended.Pages, "applied": ended.Applied,
			"pushed": ended.Pushed, "push_skipped": ended.PushSkipped, "pull_skipped": ended.PullSkipped, "pull_failed": ended.PullFailed, "push_failed": ended.PushFailed,
			"push_left": ended.PushLeft, "push_refused": ended.PushRefused, "push_waiting": ended.PushWaiting, "conflicts": ended.Conflicts,
		})
		_ = store.FinishSyncRun(context.Background(), m.pool, runID, dbStatus, errMsg, stats)
	}
	if ended.release != nil {
		ended.release()
	}
	// The slot StartSync took, 1:1 with a started run (a gate's refusal never
	// reaches finish). Non-blocking, so a stray finish cannot hang.
	if m.sem != nil {
		select {
		case <-m.sem:
		default:
		}
	}
	m.mu.Lock()
	if st != nil {
		st.Running = false
		st.FinishedAt = m.clock()
		st.Aborted = aborted
		st.BackoffSet = backoffSet
		st.LastError = errMsg
	}
	m.mu.Unlock()
}

// errRunTargetChanged is the run's last_error when the project's forge
// config names another target than the row the run started from: the run
// does not go on against the target it read — the token the row holds now,
// if any, is for the other one.
const errRunTargetChanged = "forge: the project's forge config changed after the sync started; the run does not go on against the forge it read — start the sync again"

// resolveFailure is the run's last_error for a token that did not resolve.
func resolveFailure(err error) string {
	if errors.Is(err, store.ErrForgeTargetChanged) {
		return errRunTargetChanged
	}
	return "token resolve failed"
}

// resolveToken opens the sealed PAT if the project carries a token ref; "" (no
// ref) = unauth pull. The plaintext is returned in-memory only, never logged.
// The ref and the secret are read with the row's forge config as it is now
// (store.ProjectToken): a token whose project names another target than the
// run read is store.ErrForgeTargetChanged, and the run does not send it.
func (m *SyncManager) resolveToken(ctx context.Context, project store.ProjectRow) (string, error) {
	sealed, err := store.ProjectToken(ctx, m.pool, project.ID, project.Forge)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	if st := m.runs[project.ID]; st != nil {
		st.ran.TokenRead = true
		if sealed != nil {
			st.ran.Token = sealed.Nonce
		}
	}
	m.mu.Unlock()
	if sealed == nil {
		return "", nil
	}
	box, err := m.openBox()
	if err != nil {
		return "", err
	}
	pt, _, err := box.Open(sealed.Name, sealed.Scope, sealed.Nonce, sealed.Ciphertext)
	if err != nil {
		return "", fmt.Errorf("secrets: unseal failed — authentication error (wrong master key, tampered row, or name/scope mismatch)")
	}
	return string(pt), nil
}

func strptr(s string) *string { return &s }

// sanitizeErr reduces an error to a fixed short string per class — never the URL
// or token material (leak-scan line, §5.4). A configError is fixed text that
// tells the operator what to change (a redirect not followed, a forge.api_base
// on http, a next page on another origin, a Link header that does not parse);
// it reaches last_error as it is (#474).
func sanitizeErr(err error) string {
	var rl *RateLimitError
	if errors.As(err, &rl) {
		return "rate limited"
	}
	if errors.Is(err, ErrForgeKind) {
		return ErrForgeKind.Error()
	}
	var ce *configError
	if errors.As(err, &ce) {
		return ce.msg
	}
	return "sync wire error"
}

// pushThrottleKey builds the token-scoped throttle key (§6.1). The design keys on
// (forge_kind, token_secret NAME, secret scope); under masterplan K14 each project
// seals its OWN secret ("forge.token.<project_id>"), so the NAME is per-repo and
// keying on it would give per-repo buckets — the very bug §6.1 warns of. To
// realise the per-CREDENTIAL intent (the GitHub secondary limit is per PAT), the
// key is the forge kind + a sha256 of the resolved PAT: two repos that sealed the
// SAME PAT hash to the same bucket. The hash is in-memory only, never logged.
func pushThrottleKey(forge json.RawMessage, token string) string {
	kind := "github"
	if f, err := store.ReadForgeConfig(forge); err == nil && f.Kind != "" {
		kind = f.Kind
	}
	sum := sha256.Sum256([]byte(token))
	return kind + "\x00" + hex.EncodeToString(sum[:])
}

// repoRefFromForge reads the run's repository from the project's forge
// config as every reader of the row reads it (store.ReadForgeConfig, issue
// #474): a row that names a key in two spellings does not sync — which of
// its values was meant is not known, and before, the run used the one that
// sorts last in JSONB while the project API served the other.
//
// It checks the values as the project API checks a write
// (store.CheckForgeConfig, review of PR #610): a row written before a rule
// existed does not sync until forge is set again, and the run ends before
// its first request with the rule in last_error (configRefused). Before, the run checked a
// stored api_base for credentials and a query or a fragment only; an http
// api_base, a host form the API refuses, or an owner or a repo that carries
// the request to another path went out with the token.
func repoRefFromForge(raw json.RawMessage) (RepoRef, error) {
	f, err := store.ReadForgeConfig(raw)
	switch {
	case errors.Is(err, store.ErrForgeConfigSpellings):
		return RepoRef{}, errForgeSpellings
	case err != nil:
		return RepoRef{}, fmt.Errorf("forge: invalid forge config: %w", err)
	}
	if f.Kind != "" && f.Kind != "github" {
		return RepoRef{}, ErrForgeKind
	}
	if f.Owner == "" || f.Repo == "" {
		return RepoRef{}, fmt.Errorf("forge: owner/repo required in forge config")
	}
	if err := store.CheckForgeConfig(f); err != nil {
		return RepoRef{}, refusedForgeValue(err)
	}
	return RepoRef{Owner: f.Owner, Repo: f.Repo, APIBase: f.APIBase}, nil
}

// refusedForgeValue is the run's error for a stored forge config
// store.CheckForgeConfig refuses: a configError, whose fixed text reaches
// last_error. The rules that had a text of their own keep it; every other
// rule is named in the API's words, which carry nothing of the value.
func refusedForgeValue(err error) error {
	var fe *store.ForgeValueError
	if !errors.As(err, &fe) {
		return &configError{"forge: the forge config does not pass the project API's check; the sync does not run: set forge again with PATCH /api/project/{id}"}
	}
	switch fe.Rule {
	case store.ForgeAPIBaseUnparsable:
		return errAPIBaseUnparsable
	case store.ForgeAPIBaseCredentials:
		return errAPIBaseCredentials
	case store.ForgeAPIBaseQueryFragment:
		return errAPIBaseQueryFragment
	case store.ForgeOwnerName, store.ForgeRepoName:
		return errForgeOwnerRepo
	}
	return &configError{"forge: " + fe.Error() + "; the sync does not run: set forge again with PATCH /api/project/{id}"}
}

// errAPIBaseCredentials ends a run whose forge.api_base carries userinfo
// (issue #474), before its first request. The API refuses such an api_base
// since issue #474 (handler.validateForge); a row written before still
// syncs nothing until the userinfo is gone. Before, a run without a token
// sent it to the forge as Basic credentials (net/http takes them from the
// URL when the request carries no Authorization header), and with a token
// it went unused. Refusing names the change; ignoring it would turn an
// unauthenticated sync that relied on it into a 401 or 404 without a hint.
var errAPIBaseCredentials = &configError{"forge: forge.api_base carries credentials (user:password@); the sync does not run with them: remove them from forge.api_base and set the token with forge-token-set"}

// errAPIBaseUnparsable ends a run whose forge.api_base does not parse as a
// URL (a row written before the API refused it), before its first request:
// the project API leaves such an api_base out of its answers, and the run
// ended every time in an unnamed wire error, its backoff growing.
var errAPIBaseUnparsable = &configError{"forge: forge.api_base does not parse as a URL; the sync does not run: set forge again with PATCH /api/project/{id}"}

// errAPIBaseQueryFragment ends a run whose forge.api_base carries a query or
// a fragment (a row written before the API refused it, issue #509), before its
// first request: the client appends the API path to the string, so the path
// landed in the query or the fragment and every request — a push PATCH with
// its token and body included — went to the host's root.
var errAPIBaseQueryFragment = &configError{"forge: forge.api_base carries a query or a fragment; the sync does not run: set forge again with PATCH /api/project/{id}"}

// errForgeOwnerRepo ends a run whose forge.owner or forge.repo is no GitHub
// name (a row written before the API refused it, review of PR #610), before
// its first request: the client puts both into the request path, where a '/',
// '?', '#' or a dot segment carried the request, its token included, to
// another path of the forge or into its query.
var errForgeOwnerRepo = &configError{"forge: forge.owner or forge.repo is not a plain name; the sync does not run: set forge again with PATCH /api/project/{id}"}

// errForgeSpellings ends a run whose forge config names a key in two
// spellings (repoRefFromForge), before its first request.
var errForgeSpellings = &configError{"forge: the forge config names a key in more than one spelling (e.g. api_base and API_BASE); the sync does not run: set forge again with PATCH /api/project/{id}"}

// cursor is the sync_cursor JSONB shape this wave reads/writes: an independent
// etag/since leg per entity kind (issues, comments — a comment-only change does
// not bump the issue leg) plus the shared backoff counter.
type cursor struct {
	Issues   legCursorJSON `json:"issues"`
	Comments legCursorJSON `json:"comments"`
	BackoffN int           `json:"backoff_n"`
	// Holds and OrphansUntil sit beside the legs (issue #509): a cursor
	// commit replaces a leg's object, theirs survives it.
	Holds        map[string]*holdJSON `json:"holds,omitempty"`
	OrphansUntil time.Time            `json:"orphans_until,omitzero"`
	// UnwrittenIssues and UnwrittenComments are what each leg could not take in
	// of a listing that still goes on, and the Unnamed ones what of it had no
	// number (unwritten).
	UnwrittenIssues   time.Time `json:"unwritten_issues,omitzero"`
	UnwrittenComments time.Time `json:"unwritten_comments,omitzero"`
	UnnamedIssues     time.Time `json:"unnamed_issues,omitzero"`
	UnnamedComments   time.Time `json:"unnamed_comments,omitzero"`
	// Repository is what the legs and the mappings were built against
	// (checkRepository, issue #619).
	Repository *store.ForgeRepository `json:"repository,omitempty"`
}

// legCursorJSON is one leg's cursor: the ETag and since the next run asks
// with.
type legCursorJSON struct {
	ETag  string    `json:"etag"`
	Since time.Time `json:"since"`
}

// holdJSON is a leg's hold (sync_cursor.holds.<leg>, store.HoldFetchCursor,
// issue #509): its time and its nonce. It lives beside the legs, so a cursor
// commit of a release that replaces the leg object keeps it.
type holdJSON struct {
	At time.Time `json:"at"`
	N  string    `json:"n"`
}

// decodeCursor reads sync_cursor; a value that does not decode reads as
// the zero cursor (a full listing), as before.
func decodeCursor(raw json.RawMessage) cursor {
	var c cursor
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &c)
	}
	return c
}

// start is where a run lists the leg from: its since with its ETag, or,
// under a hold, no later than the hold's time and without an ETag — whatever
// since and ETag a cursor commit that did not know the hold saved over it.
func (l legCursorJSON) start(h *holdJSON) (string, time.Time) {
	if h == nil {
		return l.ETag, l.Since
	}
	if h.At.Before(l.Since) {
		return "", h.At
	}
	return "", l.Since
}

// readHold is the nonce of leg's hold in raw, "" for none.
func readHold(raw json.RawMessage, leg string) string {
	if h := decodeCursor(raw).Holds[leg]; h != nil {
		return h.N
	}
	return ""
}

func readCursor(raw json.RawMessage) (etag string, since time.Time, backoffN int) {
	c := decodeCursor(raw)
	etag, since = c.Issues.start(c.Holds["issues"])
	return etag, since, c.BackoffN
}

func readCommentCursor(raw json.RawMessage) (etag string, since time.Time) {
	c := decodeCursor(raw)
	return c.Comments.start(c.Holds["comments"])
}
