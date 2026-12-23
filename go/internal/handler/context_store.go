package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// StoreHandler handles POST /api/store.
type StoreHandler struct {
	pool       *pgxpool.Pool
	cfg        ConfigStore
	blocktypes *blocktype.Registry
	rejectLog  writeRejectLog // issue #66: the throttled, key-attributed rejection line
}

// NewStoreHandler creates a new StoreHandler. The write rate limit comes from
// a config snapshot per request (F1-W7), not a boot copy. blocktypes feeds
// the T4 classify hook (registry-driven, never the compiled-in builtin set);
// nil in tests that don't exercise classification — the hook then logs and
// skips (block stays at the default type).
func NewStoreHandler(pool *pgxpool.Pool, cfg ConfigStore, blocktypes *blocktype.Registry) *StoreHandler {
	return &StoreHandler{pool: pool, cfg: cfg, blocktypes: blocktypes}
}

type storeRequest struct {
	Category string         `json:"category"`
	Title    string         `json:"title"`
	Content  string         `json:"content"`
	Tags     []string       `json:"tags"`
	Metadata map[string]any `json:"metadata"`
	Scope    string         `json:"scope"`
	// Sensitivity classifies the block for trust gating (F3 §3.5). Absent ⇒
	// settings default pool.default_block_sensitivity (source='default');
	// present ⇒ source='manual'. On upsert-conflict an explicit value applies
	// upgrade-only — downgrades go through the confirm-gated update path.
	Sensitivity string `json:"sensitivity,omitempty"`
	// Type sets the block's policy type explicitly (WF T10; REST only — the
	// MCP store tool deliberately carries no type field until the F6-C6
	// write-confirmation ships, decision D4). Registry-validated (422 on
	// unknown); sets type_source='manual', which permanently overrides the
	// auto-classifier (T4 semantics). Absent ⇒ auto-classification.
	Type string `json:"type,omitempty"`
	// ParentID hangs the written block under an existing one
	// (context_blocks.parent_id, the ONE structural parent — K3). Absent ⇒ no
	// parent, exactly as before this field existed; the answer shape is
	// unchanged either way (NZ-3 point 8, the follow-up T02-11 named).
	//
	// It is the first request shape in the tree that can satisfy
	// parent.mode=required, so the fourth claim gate (parentRequiredReject,
	// stage_gates.go) is a CONDITION on this route and stays a total refusal on
	// the surfaces that carry no parent. It is NOT the type's domain path: a
	// comment created here is a block with a parent, not an issue comment with
	// the title, the local sequence and the scope the issue verbs derive.
	//
	// The value is a full block uuid in the SAME scope this write resolves to
	// (the comment-scope invariant of §5.2, read as "child and parent share a
	// scope"). The write scope is decided by the scope gate, not by the parent —
	// the upsert key is (category, title, scope), so letting the parent pick the
	// scope would silently move the block a repeat save addresses. Unknown,
	// archived, foreign-scope, malformed and self-referencing ids answer ONE
	// class (422 unknown_parent), so the field is no existence oracle.
	ParentID string `json:"parent_id,omitempty"`
	// Supersedes declares that the written block replaces another one (issue
	// #197): a block id in the SAME scope this write resolves to. The
	// declaration is applied in the write's own transaction
	// (store.UpsertBlockSupersedes): a pinned supersedes dream link, and the
	// target becomes a snapshot with superseded_by = the written block, which a
	// query without a date then no longer returns. Unknown, archived,
	// foreign-scope, malformed and self-referencing ids answer ONE class (422
	// unknown_supersedes); state conflicts answer 409 supersedes_conflict,
	// chunk rows and non-linkable types 422 supersedes_not_allowed. Absent ⇒
	// the write is exactly what it was before the field existed, and the
	// block's earlier declarations stay.
	Supersedes string `json:"supersedes,omitempty"`
}

// parentNotLinkableMsg is the ONE answer to every parent_id this route cannot
// hang a block under — unknown id, archived block, block in another scope,
// malformed uuid, and the write's own identity — and it is deliberately the same
// sentence for all five: told apart, they would answer "does this uuid exist"
// and "is it yours" for any id a caller cares to try. It is the /api/store
// wording of the rule the issue arms keep with their uniform 404
// (store.ErrLinkScopeViolation, structlinks.go).
const parentNotLinkableMsg = "parent_id: no parent of this write's scope with that id — unknown, " +
	"archived, foreign-scope, malformed and self-referencing ids answer alike, so the field is no " +
	"existence oracle"

// HandleStore processes upsert requests with auto-embedding.
func (h *StoreHandler) HandleStore(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)

	// Auth from middleware context.
	authResult := AuthResultFromContext(ctx)
	if authResult == nil || !authResult.IsValid {
		writeJSONReject(w, classUnauthorized.reject("unauthorized"))
		return
	}

	// Parse body.
	var req storeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		slog.Warn("store: invalid request body", "error", err, "request_id", reqID)
		writeJSONReject(w, classInvalidBody.reject("Invalid request body"))
		return
	}

	// The write gates: required fields → size caps → sensitivity → the I7 claim
	// gates (category, provenance key, type + the WF T10 registry check) → the
	// G40 credentials detector → write scope → write rate limit. Until T03-2
	// this route spelled that chain out a second time, in the same order and
	// with the same prose, while runStageWriteGates already claimed to be the
	// one chain of REST, MCP-direct and MCP-staged (stage_gates.go). The claim
	// is now wired: the doc comment there and the parity probes hold because
	// this arm CALLS the chain, not because four copies happen to agree.
	//
	// res is what the gates DECIDED, not merely what they let pass: the
	// resolved scope, whether the caller named it, the post-detector
	// sensitivity and the post-detector metadata. Everything below reads THOSE
	// values (mcp.go does the same at its own call site) — reading req.Metadata
	// again would drop the detector's annotation for a caller that sent none.
	//
	// ONE config snapshot for the whole request — per tenant, resolved from
	// the request context (MT 06-C5), so a tenant's own default sensitivity
	// applies. The write limit is not in it: the chain reads the key's budget
	// from the settings rows where it counts against it (requestWriteLimit).
	snap := h.cfg.SnapshotForRequest(ctx)
	classifySet := h.classifySet(ctx)
	res, rej := runStageWriteGates(ctx, h.pool, classifySet, authResult, req,
		snap.Pool.DefaultBlockSensitivity, h.cfg, reqID)
	if rej != nil {
		h.reject(w, ctx, authResult, req, rej)
		return
	}

	// The named parent is resolved BEFORE anything is written (NZ-3 point 8).
	if rej := parentPreflight(ctx, h.pool, req, res.WriteScope, reqID); rej != nil {
		h.reject(w, ctx, authResult, req, rej)
		return
	}

	// Identical-content shortcut: answer noop when the write would change
	// nothing.
	//
	// "Nothing" covers everything the upsert would rewrite, not only the
	// content (issue #64): a content-hash-only check answered noop for a write
	// whose tags, metadata, sensitivity upgrade or type differed and dropped
	// them behind a success answer. Such a write now takes the upsert below —
	// tags are the request's; on identical content its metadata is merged into
	// the stored document and the embedding and the guard verdict stay
	// (store.UpsertBlock) — and the answer says so (action "updated",
	// changed [...]), so no client has to infer from a missing action field
	// what happened.
	//
	// A write that NAMES a parent never takes the shortcut: the shortcut answers
	// "identical_content" without touching the row, so a repeat save that adds a
	// parent would be told "nothing to do" while the parent it asked for was
	// never written. The condition costs one upsert on a payload that is
	// otherwise a no-op and is the only way the field can mean what it says.
	//
	// A write that NAMES a block it supersedes skips the shortcut for the same
	// reason: the declaration is part of the write, and a repeat save that adds
	// one must not be answered "nothing to do".
	var changed []string
	if req.ParentID == "" && req.Supersedes == "" {
		match, err := store.IdenticalContentMatch(ctx, h.pool, req.Content, res.WriteScope, req.Category, req.Title,
			req.Tags, res.Metadata, res.Sens, req.Type)
		if err != nil {
			logRequestError(ctx, "store: hash noop check error", "error", err, "request_id", reqID)
			h.reject(w, ctx, authResult, req, classInternal.reject("Internal server error"))
			return
		}
		if match.Unchanged() {
			writeJSON(w, http.StatusOK, map[string]any{
				"success":     true,
				"action":      "noop",
				"reason":      "identical_content",
				"existing_id": match.ID,
			})
			return
		}
		changed = match.Changed()
	}

	// F6-C6 scope boundary (D-E1, DECISIONS §Klarstellung): REST stays a
	// DIRECT write path — deliberately. The stage-then-confirm dance lives on
	// the LLM surfaces only (MCP store, D-W5; chat tools, D-W6+); a
	// confirm_writes key writing over REST is not gated here. Gating LLM
	// writes is the calling harness's job — this endpoint serves human-driven
	// clients (CLI, scripts). The handler-level placement (never in
	// store.UpsertBlock) still matters: digest/dream write through UpsertBlock
	// internally and must never self-stage.

	// Execute upsert — with the parent link in the same transaction when the
	// write names one (upsertStoreBlockWithParent).
	var block *store.Block
	var err error
	if req.ParentID == "" {
		block, err = upsertStoreBlock(ctx, h.pool, classifySet, authResult.ApiKeyID, req.Category, req.Title, req.Content,
			req.Tags, res.Metadata, res.WriteScope, res.ScopeExplicit, res.Sens, req.Type, req.Supersedes)
	} else {
		block, err = upsertStoreBlockWithParent(ctx, h.pool, classifySet, authResult.ApiKeyID, req, res)
	}
	store.BookRefusedWrites(ctx, h.pool, authResult.ApiKeyID, err)
	if errors.Is(err, store.ErrLinkScopeViolation) {
		h.reject(w, ctx, authResult, req, classUnknownParent.reject(parentNotLinkableMsg))
		return
	}
	if err != nil {
		// I7/S3: the conflicting row is a derivative. The refusal is decided in
		// the store (atomic with the row lock) and answered here as 403.
		h.reject(w, ctx, authResult, req, upsertFailureReject(ctx, err, reqID))
		return
	}

	// Welle 44 / WF T4: Auto-classify type_name from the registry
	// snapshot (rules are data now; type_source='manual' blocks are never
	// re-classified). No-op when no rule matches (default type stays).
	// The post-upsert classification reuses this request's set: one rule generation per request.
	// The block is committed: a client that leaves now must not leave it
	// unclassified (issue #453), so the classification runs detached.
	// The answer below names the type the hook filed the block as (#565).
	fctx, cancel := followUpContext(ctx)
	if err := store.ClassifyWrittenBlock(fctx, h.pool, classifySet, block); err != nil {
		slog.Warn("store: auto-classify failed", "error", err, "block_id", block.ID, "request_id", reqID)
	}
	cancel()

	// Log write (fire-and-forget in background).
	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// A key deleted by its tenant's delete after the write committed (issue
		// #555) leaves nothing to book on; the delete takes the block as well.
		if logErr := store.LogAccess(bgCtx, h.pool, authResult.ApiKeyID, block.ID, "write"); logErr != nil && !errors.Is(logErr, store.ErrRequestKeyGone) {
			slog.Error("store: write log error", "error", logErr, "request_id", reqID)
		}
	}()

	// Enrich temporal data (fire-and-forget).
	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// Always populated: createdAt is included as meta-anchor even without content times.
		if _, err := store.RefreshBlockTemporal(bgCtx, h.pool, block); err != nil {
			slog.Error("store: temporal refresh failed", "error", err, "block_id", block.ID, "request_id", reqID)
		}
	}()

	// The answer shows the block's guard verdict as the read paths do: only
	// when the matched block lies in the request's read scopes (an overwrite
	// keeps the stored verdict, and the upsert RETURNING reads it raw).
	redactWrittenGuardVerdicts(ctx, h.pool, authResult, block)

	// Embedding generated async by scheduler backfill loop.
	resp := map[string]any{
		"success": true,
		"block":   block,
	}
	if req.Supersedes != "" {
		// The block this write superseded — only on a write that named one, so
		// every other answer keeps its shape.
		resp["supersedes"] = strings.ToLower(req.Supersedes)
	}
	if changed != nil {
		// The content was identical when checked, and these are the parts
		// the check found different — the reason this write was not a noop.
		// Absent on every other upsert, whose answer keeps its {success,
		// block} shape. The check runs outside the upsert's transaction: a
		// concurrent writer changing the content in between makes this
		// answer stale, never the row (UpsertBlock decides on its own locked
		// pre-read).
		resp["action"] = "updated"
		resp["reason"] = "identical_content"
		resp["changed"] = changed
	}
	if res.Sens.Manual && block.Sensitivity != string(res.Sens.Value) {
		// Upsert-conflict downgrade rejected (upgrade-only write path): say so
		// instead of silently keeping the higher level.
		resp["warnings"] = []string{fmt.Sprintf(
			"sensitivity %s not applied: existing block is %s — downgrades need manage update with confirm_sensitivity_downgrade",
			res.Sens.Value, block.Sensitivity)}
	}
	writeJSON(w, http.StatusOK, resp)
}

// reject answers a write refused after its body parsed and writes the
// key-attributed rejection line (issue #66, write_reject_log.go). Every refusal
// of HandleStore past the body parse goes through it; the two before it do not
// — an unauthenticated request has no key to name, and an unparsable body has
// no write to name (it keeps its own WARN line).
func (h *StoreHandler) reject(w http.ResponseWriter, ctx context.Context, ar *auth.AuthResult, req storeRequest, rej *writeReject) {
	h.rejectLog.record(ctx, ar.ApiKeyID, req.Category, req.Scope, rej)
	writeJSONReject(w, rej)
}

// parentPreflight resolves the parent a write NAMED, before anything is
// written or locked. nil = this write names no parent, or names one it may
// hang under.
//
// It answers the routine refusals — a typo, a parent in another scope, an
// archived one — before the write's transaction takes its scope lock and row
// locks. It grants nothing: the transaction checks the parent again, locked
// (upsertStoreBlockWithParent), and store.ParentLinkable answers unknown,
// archived, foreign-scope, malformed and self-referencing ids with ONE error,
// so the pre-check cannot become an existence oracle either. The
// self-reference is why it takes the whole request: (category, title, scope)
// is the upsert key, so a parent carrying that identity IS the row this write
// is about, and only a check that knows both can refuse it before the upsert.
func parentPreflight(ctx context.Context, pool *pgxpool.Pool, req storeRequest, writeScope, reqID string) *writeReject {
	parentID := req.ParentID
	if parentID == "" {
		return nil
	}
	if err := store.ParentLinkable(ctx, pool, parentID, writeScope, req.Category, req.Title); err != nil {
		if !errors.Is(err, store.ErrLinkScopeViolation) {
			logRequestError(ctx, "store: parent lookup error", "error", err, "request_id", reqID)
			return classInternal.reject("Internal server error")
		}
		return classUnknownParent.reject(parentNotLinkableMsg)
	}
	return nil
}

// upsertStoreBlockWithParent writes a block that names a parent: the upsert (a
// declared supersedes included) and the parent link in ONE transaction, through
// the halves of a block batch — store.UpsertBlocks with this one item and no
// budget (a single store books after its commit, as it always has). The
// transaction locks the parent FOR SHARE and checks it again (unknown,
// archived, another scope, the write's own identity), refuses a parent that
// would close a parent cycle (store.LinkBlockParent), and links through
// store.PutBlockParent, the ONE parent_id write path. Any refusal is
// store.ErrLinkScopeViolation and writes nothing (issue #211): until then the
// link was a second transaction after the upsert, and a parent archived,
// deleted or moved between the pre-check and the link — or a process that
// ended between the two commits — left the block written without the parent
// its type may demand. The WRITE scope is still the gate's, not the parent's:
// the upsert key is (category, title, scope), and a parent-derived scope
// would move the block a repeat save addresses.
func upsertStoreBlockWithParent(ctx context.Context, pool *pgxpool.Pool, set *blocktype.Set, apiKeyID string,
	req storeRequest, res *stageWriteGateResult,
) (*store.Block, error) {
	results, err := store.UpsertBlocks(ctx, pool, []store.BatchUpsert{{
		Category: req.Category, Title: req.Title, Content: req.Content, Tags: req.Tags,
		Metadata: res.Metadata, Scope: res.WriteScope, ScopeExplicit: res.ScopeExplicit, Sens: res.Sens,
		TypeName: req.Type, Supersedes: req.Supersedes, ParentID: req.ParentID,
	}}, apiKeyID, set, nil)
	var block *store.Block
	if len(results) > 0 {
		block = results[0].Block
	}
	return block, err
}

// blockSizeLimit checks the shared write-path size caps. Empty = within
// limits; otherwise the 413 message. Update path checks the same caps on its
// optional fields.
func blockSizeLimit(category, title, content string, tags []string) string {
	switch {
	case len(category) > 100:
		return "Category exceeds 100 characters"
	case len(title) > 500:
		return "Title exceeds 500 characters"
	case len(content) > store.MaxBlockContentBytes:
		return "Content exceeds 50KB"
	case store.TagOverCap(tags):
		return tagOverCapMsg
	}
	return ""
}

// tagOverCapMsg refuses a tag over store.MaxTagBytes on the block and blob
// write paths (issue #569: such a tag failed the statement at the GIN index's
// entry limit and answered 500).
var tagOverCapMsg = fmt.Sprintf("Tag exceeds %d bytes", store.MaxTagBytes)

// issueTitleCapMsg is the refusal of store.ErrIssueTitle on the issue verbs.
var issueTitleCapMsg = fmt.Sprintf("title or author exceeds %d bytes", store.MaxTagBytes)

// sizeCapReject maps the store's own size refusals of a write (issue #569)
// onto the answer of the gates, 413 size_cap: a tag over the cap that no gate
// checked (store.ErrTagOverCap, a confirm card staged before the cap), a title
// over the index's (store.ErrTitleOverCap, the same), and
// tags or metadata over the block's bounds (store.BlockBoundError). nil = err
// is neither.
func sizeCapReject(err error) *writeReject {
	var bound *store.BlockBoundError
	switch {
	case errors.Is(err, store.ErrTagOverCap):
		return classSizeCap.reject(tagOverCapMsg)
	case errors.Is(err, store.ErrTitleOverCap):
		return classSizeCap.reject(fmt.Sprintf("Title exceeds %d bytes", store.MaxTitleBytes))
	case errors.As(err, &bound):
		return classSizeCap.reject(bound.Error())
	}
	return nil
}

// applyWriteDetector is the request-scoped wrapper around the ONE detector
// implementation, store.ApplyWriteDetector (Wissens-Ebenen V-W8): the verdict
// itself — upgrade-only to credentials, Detector set (source='pattern' in the
// upsert), metadata carrying the secret-free reason and never the matched
// secret — lives in the store, where UpsertBlock applies it to every write
// path. The handler keeps this call because the STAGED path needs the verdict
// before the write: it is pinned into the hash-bound canonical payload
// (store/confirm_payload.go:47-51). Only the logging is handler-local — this is
// the sole caller that owns a request id.
func applyWriteDetector(content, reqID string, sens store.SensitivityWrite, metadata map[string]any) (store.SensitivityWrite, map[string]any) {
	sens, metadata, m := store.ApplyWriteDetector(content, sens, metadata)
	if m != nil {
		slog.Info("store: credentials pattern detected — sensitivity forced to credentials",
			"kind", m.Kind, "request_id", reqID)
	}
	return sens, metadata
}

// storeSensitivity resolves the write intent: explicit request value (manual,
// validated against the hard level set) over the settings default. Non-empty
// errMsg = 400.
func storeSensitivity(def backends.Sensitivity, requested string) (store.SensitivityWrite, string) {
	if requested == "" {
		return store.SensitivityWrite{Value: def}, ""
	}
	s := backends.Sensitivity(requested)
	if !backends.ValidSensitivity(s) {
		return store.SensitivityWrite{}, "Invalid sensitivity: must be credentials|personal|internal|public"
	}
	return store.SensitivityWrite{Value: s, Manual: true}, ""
}

// contains checks if a string slice contains a value.
func contains(slice []string, val string) bool {
	for _, s := range slice {
		if s == val {
			return true
		}
	}
	return false
}

// writableBlockScopes returns the scopes a key may WRITE blocks to. It is the
// SINGLE source of truth for the block write gate — store create, manage update,
// manage delete and guard-resolve all use it, so a key can mutate exactly the
// scopes this formula yields. The formula (078, E4b) is:
//
//	[home_scope] ∪ (write_scopes ∩ (allowed_scopes ∪ {home_scope})) ∪ {shared-if-allowed}
//
//   - home_scope is always writable and always element [0] (the minimal view, never
//     empty) — a read-only grant never widens it (v4.0.1 line).
//   - 'shared' stays writable only when it is in allowed_scopes (the collaboration
//     scope of the default tenant) — unchanged from pre-078.
//   - write_scopes widen the set, but ONLY intersected with what the key may READ
//     (allowed ∪ home). This is enforcement path (b) of the double invariant: a
//     write_scope left STALE by a later allowed_scopes shrink falls out of the
//     intersection HERE — fail-closed at one eval point, not re-checked at N write
//     sites. Other allowed_scopes with no matching write_scope stay read-only.
//
// A narrowed request (Achse 02 C-1) writes exactly its narrowing's write
// scope and nothing else: its set is Narrowed.Writable ([Write], or empty
// when the request names none). narrowAuth admitted that scope only if it
// lies in this formula's set of the unnarrowed key.
func writableBlockScopes(ar *auth.AuthResult) []string {
	if ar.Narrowed != nil {
		return ar.Narrowed.Writable
	}
	scopes := []string{ar.HomeScope}
	if contains(ar.AllowedScopes, "shared") {
		scopes = append(scopes, "shared")
	}
	// write_scopes ∩ (allowed_scopes ∪ {home_scope}): a write_scope is honoured only
	// if the key also holds a read right for it. Dedup against what is already in the
	// set (home / shared) keeps the output stable.
	for _, ws := range ar.WriteScopes {
		if contains(scopes, ws) {
			continue
		}
		if ws == ar.HomeScope || contains(ar.AllowedScopes, ws) {
			scopes = append(scopes, ws)
		}
	}
	return scopes
}

// resolveWriteScope is the ONE evaluation of the write-scope gate on top of
// that set: an absent (empty) request scope resolves to the key's home scope,
// a NAMED one has to lie in writableBlockScopes(ar) or the write is refused
// with the single scope_denied verdict.
//
// It became a function on 2026-08-25 (E-M4), when the MCP `store` and
// `blob_store` tools grew an optional `scope` of their own. Until then the
// rule was spelled out inline at three sites (REST /api/store, the stage
// gates, blobWriteGate) — and a fourth and fifth surface reaching the gate is
// exactly the moment a copied formula starts to drift. The blob surface
// already paid that bill once (Gap-C0-c, wave B3: a second, narrower formula
// refused every blob write to a scope whose BLOCKS the same key could write),
// so the formula now has one name and one call site per surface.
//
// explicit reports whether the caller NAMED the scope — it is what
// store.UpsertBlock takes as scopeExplicit. The function is PURE: a surface
// that has to know the resolved scope before the gate chain runs (the MCP
// store tool's scoped hash-NOOP check) may call it twice without risking a
// second, disagreeing verdict.
//
// A narrowed request resolves an absent scope to its narrowing's write scope
// instead of the home scope, and without one it writes nothing: the write is
// refused with the same scope_denied verdict.
func resolveWriteScope(ar *auth.AuthResult, requested string) (scope string, explicit bool, rej *writeReject) {
	if requested == "" {
		if ar.Narrowed != nil {
			if ar.Narrowed.Write == "" {
				return "", false, classScopeDenied.reject("This narrowed request names no write scope (" + HeaderWriteScope + ")")
			}
			return ar.Narrowed.Write, false, nil
		}
		return ar.HomeScope, false, nil
	}
	if !contains(writableBlockScopes(ar), requested) {
		return "", false, classScopeDenied.reject("Cannot write to requested scope")
	}
	return requested, true, nil
}

// redactWrittenGuardVerdicts is the guard redaction of a write answer
// (store.RedactGuardVerdicts) against the request's read scopes — under a
// narrowing the named ones. A failure is logged; the redaction has then
// dropped every verdict (fail-closed), and the committed write is answered.
func redactWrittenGuardVerdicts(ctx context.Context, pool *pgxpool.Pool, ar *auth.AuthResult, blocks ...*store.Block) {
	if err := store.RedactGuardVerdicts(ctx, pool, ar.ReadScopes, blocks...); err != nil {
		logRequestError(ctx, "write answer: guard verdict redaction failed, verdicts dropped", "error", err,
			"request_id", RequestIDFromContext(ctx))
	}
}

// writeJSON writes a JSON response with the given status code.
func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		logEncodeError(w, "failed to encode JSON response", "error", err)
	}
}

// classifySet resolves the caller's block-type policy set for the classify
// hook. nil registry (tests without classify wiring) → nil set: the hook
// fails loudly in its error return instead of silently using a compiled-in
// set — the T4 policy-effect gate depends on the DB registry being the source.
func (h *StoreHandler) classifySet(ctx context.Context) *blocktype.Set {
	if h.blocktypes == nil {
		return nil
	}
	return h.blocktypes.SnapshotForRequest(ctx)
}

// upsertFailureReject renders a failed store.UpsertBlock: the I7/S3 sentinel
// becomes 403 provenance_protected, an explicit type on the conflict row of a
// comment or an issue 409 constraint (retypeBoundReject,
// issue #280), a refused supersedes declaration its own
// class (supersedesReject, issue #197), a size the store refused
// 413 size_cap (sizeCapReject, issue #569), every other fault stays the opaque 500
// and is logged. Split out of HandleStore so the refusal and the fault do not share
// a branch at the call site — and so the MCP arm can answer the identical class
// through provenanceRejectOr.
//
// Note the asymmetry that is deliberate: a refusal is NOT logged at error
// level. It is a client being told no, not a server fault, and at the target
// corpus scale a rejected write must not be able to fill the error log.
func upsertFailureReject(ctx context.Context, err error, reqID string) *writeReject {
	if rej := provenanceRejectOr(err, retypeBoundReject(err)); rej != nil {
		return rej
	}
	if rej := supersedesReject(err); rej != nil {
		return rej
	}
	if rej := sizeCapReject(err); rej != nil {
		return rej
	}
	logRequestError(ctx, "store: upsert error", "error", err, "request_id", reqID, "write_outcome", writeOutcome(err))
	return classInternal.reject("Internal server error")
}
