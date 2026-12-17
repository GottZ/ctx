// pack_import.go — the server half of the ctx-pack/1 import:
// POST /api/pack/import/{begin,window,
// finish}.
//
// The import is the point where FOREIGN TEXT becomes knowledge, so it carries
// the whole trust model in three steps, each with its own
// boundary:
//
//	begin  — the trust boundary: the manifest is verified by internal/packfmt
//	         (the same package `ctx pack verify` runs), the scope must exist,
//	         be writable to the key and follow "<tenant-slug>:pack-<name>", and
//	         the pack identity is bound to the one the server assigned before.
//	window — the write boundary: every block is checked against the manifest
//	         stored by begin (file listed, bytes hash to the listed sha256, the
//	         strict frontmatter, the store's caps) before ONE transaction
//	         writes it with the pack mark and books the budget per block.
//	finish — the completeness boundary: every window delivered AND the store
//	         holding blocks_expected blocks of this version. The answer is
//	         "complete" or "incomplete", never the client's own count.
//
// There is no second verifier: the server builds an fs.FS over the window's
// decoded bytes and hands it to packfmt.VerifyWindow, exactly as the CLI hands
// os.DirFS(dir) to packfmt.Verify. A rule that drifted between the two would
// be a pack that passes `ctx pack verify` and is refused by the server.
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"path"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/store"
)

const (
	// maxPackWindowBlocks is the format's own window cap:
	// ≤ 100 blocks per request. The effective window is the smaller of it and
	// writes.batch_max_items, so one window can never exceed the batch cap the
	// store books against.
	maxPackWindowBlocks = 100
)

// PackImportHandler serves the three import steps. cfg feeds the request's
// config snapshot (the sensitivity default, the batch cap, the write budget).
type PackImportHandler struct {
	pool *pgxpool.Pool
	cfg  ConfigStore
}

// NewPackImportHandler builds the handler. A nil cfg (test wiring) answers
// with the zero config snapshot: no budget, batch cap 0 — begin then refuses
// with 422 (an import needs a positive batch cap), which is the honest answer
// for a server that cannot book writes.
func NewPackImportHandler(pool *pgxpool.Pool, cfg ConfigStore) *PackImportHandler {
	return &PackImportHandler{pool: pool, cfg: cfg}
}

// packBeginRequest is the body of POST /api/pack/import/begin: the pack.json
// head (flat — format, name, version, title, …, blocks) plus the two values
// the FORMAT deliberately does not carry (rule 7): the target scope
// and the operator's sensitivity.
type packBeginRequest struct {
	packfmt.Manifest
	Scope       string `json:"scope"`
	Sensitivity string `json:"sensitivity"`
	// DryRun answers the window count without writing the import row — the
	// CLI's --dry-run, which reports what the import WOULD cost.
	DryRun bool `json:"dry_run"`
	// ConfirmVersionJump is the operator's confirmation for a version jump of
	// more than one (an unconfirmed jump could let a
	// manipulated pack.json with version 2^31 block every later update). CLI:
	// --confirm-version-jump.
	ConfirmVersionJump bool `json:"confirm_version_jump"`
	// AdoptNewIdentity is the operator's explicit decision to rotate the bound
	// pack_uuid: old blocks of the pack in
	// the scope are archived in the begin transaction and the import continues
	// as a first import under a fresh uuid. Without it an ambiguous identity
	// stays 409 pack_identity_mismatch.
	AdoptNewIdentity bool `json:"adopt_new_identity"`
	// Windows is the number of windows the client will send (optional). The
	// client plans byte-bounded windows before begin; the server validates
	// ceil(blocks/window_size) <= windows <= blocks and stores windows_total =
	// windows. Absent keeps the block-count plan ceil(blocks/window_size).
	Windows *int `json:"windows,omitempty"`
}

// packWindowRequest is the body of POST /api/pack/import/window: the pack
// identity, the window's index and its blocks (file name + the file's bytes as
// text). The sensitivity is the operator's, sent on every window by the CLI;
// absent means the level begin stored (never the instance default).
type packWindowRequest struct {
	PackUUID    string            `json:"pack_uuid"`
	Window      int               `json:"window"`
	Blocks      []packWindowBlock `json:"blocks"`
	Sensitivity string            `json:"sensitivity"`
}

// packWindowBlock is one block file of a window.
type packWindowBlock struct {
	File    string `json:"file"`
	Content string `json:"content"`
}

// packFinishRequest is the body of POST /api/pack/import/finish: just the
// identity. What is complete is decided on the server's state and the store,
// not on a client's report.
type packFinishRequest struct {
	PackUUID string `json:"pack_uuid"`
}

// packWindowFS is the fs.FS the server hands to packfmt.VerifyWindow: the
// window's files, decoded from the request. It is deliberately tiny and
// read-only — a pack from a foreign source is foreign text, and the verifier
// must see exactly the bytes the write will store.
type packWindowFS map[string][]byte

func (m packWindowFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	data, ok := m[name]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return &packWindowFile{name: name, r: bytes.NewReader(data), size: int64(len(data))}, nil
}

type packWindowFile struct {
	name string
	r    *bytes.Reader
	size int64
}

func (f *packWindowFile) Stat() (fs.FileInfo, error) { return packWindowInfo{f.name, f.size}, nil }
func (f *packWindowFile) Read(p []byte) (int, error) { return f.r.Read(p) }
func (f *packWindowFile) Close() error               { return nil }

type packWindowInfo struct {
	name string
	size int64
}

func (i packWindowInfo) Name() string       { return path.Base(i.name) }
func (i packWindowInfo) Size() int64        { return i.size }
func (i packWindowInfo) Mode() fs.FileMode  { return 0o644 }
func (i packWindowInfo) ModTime() time.Time { return time.Time{} }
func (i packWindowInfo) IsDir() bool        { return false }
func (i packWindowInfo) Sys() any           { return nil }

// packImportFindings renders a verifier report as the refusal message: the
// findings are the reason, one per line, so an operator can fix the pack.
func packImportFindings(step string, rep packfmt.Report) string {
	msg := fmt.Sprintf("%s: the pack is not valid ctx-pack/1", step)
	for _, f := range rep.Findings {
		msg += "\n  " + f.String()
	}
	return msg
}

// packScopeTenantAllowed is the handler half of the pack route guard,
// next to the route middleware RequireAdminOrTenantAdmin): a tenant admin of
// tenant A must never import, remove or purge a scope owned by tenant B, even
// when the key holds a write grant for that scope. Owner tenant == the
// caller's tenant; a server admin may act on any scope. A scope no tenant
// owns answers false, so it is indistinguishable from a foreign one (no
// oracle).
func packScopeTenantAllowed(ctx context.Context, pool *pgxpool.Pool, ar *auth.AuthResult, scope string) (bool, error) {
	if ar.IsServerAdmin() {
		return true, nil
	}
	ownerTenantID, _, found, err := store.ScopeTenant(ctx, pool, scope)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	return ownerTenantID == ar.TenantID, nil
}

// packScopeReject is the scope gate of begin: the scope must lie in the key's
// writable set, be owned by a tenant (a context_tenant_scopes row), be that
// tenant's "<slug>:pack-<name>", and belong to the caller's own
// tenant unless the caller is a server admin. ONE answer for all failures
// (classMixedScope): a key that may not write the scope learns neither
// whether the scope exists nor which pack names live there, and a tenant
// admin with a cross-tenant write grant cannot tell a foreign scope from an
// unknown one (kein Oracle). No automatic scope
// creation — `manage scope-create` is a runbook step.
func (h *PackImportHandler) packScopeReject(ctx context.Context, ar *auth.AuthResult, scope, packName string) (*writeReject, error) {
	const msg = "the import scope must be an existing scope this key may write, named \"<tenant-slug>:pack-<name>\" " +
		"(create it first: manage scope-create is an operator step, not part of the import)"
	if !contains(writableBlockScopes(ar), scope) {
		return classMixedScope.reject(msg), nil
	}
	ownerTenantID, slug, ok, err := store.ScopeTenant(ctx, h.pool, scope)
	if err != nil {
		return nil, err
	}
	if !ok || scope != slug+":pack-"+packName ||
		(!ar.IsServerAdmin() && ownerTenantID != ar.TenantID) {
		return classMixedScope.reject(msg), nil
	}
	return nil, nil
}

// snapshot is the request's config snapshot; a handler wired without a config
// store (a unit test) reads the zero config, which begin refuses (batch cap 0)
// rather than guessing a budget.
func (h *PackImportHandler) snapshot(ctx context.Context) *config.Config {
	if h.cfg == nil {
		return &config.Config{}
	}
	return h.cfg.SnapshotForRequest(ctx)
}

// decodePackBegin reads and verifies the begin body: decode, canonical
// manifest hash, packfmt.VerifyManifest. ok false means the caller already
// wrote the rejection.
func decodePackBegin(w http.ResponseWriter, r *http.Request, ctx context.Context) (packBeginRequest, packfmt.Manifest, bool) {
	var req packBeginRequest
	reqID := RequestIDFromContext(ctx)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeHouseTooLarge(w, r, tooLarge.Limit)
			return req, packfmt.Manifest{}, false
		}
		slog.Warn("pack import begin: invalid request body", "error", err, "request_id", reqID)
		writeJSONReject(w, classInvalidBody.reject("Invalid request body"))
		return req, packfmt.Manifest{}, false
	}
	rawManifest, err := json.Marshal(req.Manifest)
	if err != nil {
		internalError(w, ctx, "pack import begin: marshal manifest", err)
		return req, packfmt.Manifest{}, false
	}
	man, rep, err := packfmt.VerifyManifest(rawManifest)
	if err != nil {
		slog.Warn("pack import begin: manifest unreadable", "error", err, "request_id", reqID)
		writeJSONReject(w, classPackInvalid.reject("begin: pack.json is unreadable"))
		return req, packfmt.Manifest{}, false
	}
	if !rep.OK() {
		writeJSONReject(w, classPackInvalid.reject(packImportFindings("begin", rep)))
		return req, packfmt.Manifest{}, false
	}
	return req, man, true
}

// beginGates is the ordered pre-write gate of begin: scope convention/ownership
// (one answer, classMixedScope), the `pack` type registration (422
// unknown_type) and the operator sensitivity. A refusal returns rej; a DB
// failure returns err.
func (h *PackImportHandler) beginGates(ctx context.Context, ar *auth.AuthResult,
	req packBeginRequest, snap *config.Config,
) (store.SensitivityWrite, *writeReject, error) {
	if rej, err := h.packScopeReject(ctx, ar, req.Scope, req.Name); err != nil {
		return store.SensitivityWrite{}, nil, err
	} else if rej != nil {
		return store.SensitivityWrite{}, rej, nil
	}
	// The type-registration gate: the receiver must have the `pack` block type registered
	// (migration 204) before a single block or import row is written. A pack
	// imported into an instance without the type would land as a type-less /
	// untrusted row or be re-typed by the classifier — refusing 422
	// unknown_type here is fail-closed and comes before dry-run too.
	if ok, err := store.PackTypeRegistered(ctx, h.pool); err != nil {
		return store.SensitivityWrite{}, nil, err
	} else if !ok {
		return store.SensitivityWrite{}, classUnknownType.reject(
			"begin: the block type \"pack\" is not registered on this instance — register it before importing a pack"), nil
	}
	sens, msg := storeSensitivity(snap.Pool.DefaultBlockSensitivity, req.Sensitivity)
	if msg != "" {
		return store.SensitivityWrite{}, classInvalidSensitivity.reject(msg), nil
	}
	// The import is always an operator act: the level is stamped 'manual',
	// whether it was named or is the instance default.
	// The level is stored on the import row, so every window writes
	// at THIS level; no window re-reads the instance default. The G40 detector
	// may only RAISE it per block.
	sens.Manual = true
	return sens, nil, nil
}

// writeBeginRefusal renders the store's locked refusal decisions (409) with
// their documented classes and messages.
func writeBeginRefusal(w http.ResponseWriter, req packBeginRequest, man packfmt.Manifest, ref *store.PackBeginRefusal) {
	switch ref.Kind {
	case store.PackBeginRefuseIdentityMismatch:
		writeJSONReject(w, classPackIdentityMismatch.reject(fmt.Sprintf(
			"begin: the blocks of pack %q in scope %q carry %d different pack identities (%v) — "+
				"an operator must decide with --adopt-new-identity which identity the pack keeps",
			man.Name, req.Scope, len(ref.UUIDs), ref.UUIDs)))
	case store.PackBeginRefuseVersionRegression:
		writeJSONReject(w, classVersionRegression.reject(fmt.Sprintf(
			"begin: pack %q version %d is a downgrade of the stored version %d in scope %q — a pack version only moves forward",
			man.Name, man.Version, ref.Version, req.Scope)))
	case store.PackBeginRefuseVersionImmutable:
		writeJSONReject(w, classVersionImmutable.reject(fmt.Sprintf(
			"begin: pack %q version %d in scope %q was already accepted with another manifest_sha256 (%s ≠ %s) — a version is immutable, publish a new version",
			man.Name, man.Version, req.Scope, man.ManifestSHA256, ref.ManifestSHA256)))
	case store.PackBeginRefuseVersionJump:
		writeJSONReject(w, classVersionJump.reject(fmt.Sprintf(
			"begin: pack %q jumps from version %d to %d in scope %q — confirm the jump with confirm_version_jump (CLI --confirm-version-jump)",
			man.Name, ref.Version, man.Version, req.Scope)))
	case store.PackBeginRefuseAdoptUnambiguous:
		writeJSONReject(w, classPackInvalid.reject(fmt.Sprintf(
			"begin: pack %q in scope %q has an unambiguous identity — adopt_new_identity applies only when the blocks carry "+
				"more than one disagreeing pack_uuid; drop the flag and send the update normally",
			man.Name, req.Scope)))
	default:
		writeJSONReject(w, classInternal.reject("begin: unknown refusal"))
	}
}

// HandleBegin is POST /api/pack/import/begin. It verifies the manifest, the
// scope and the pack identity and writes the import row — or, with dry_run,
// only answers the window count. Identity resolution and version rules run in
// the same store transaction as the advisory lock and the row write.
func (h *PackImportHandler) HandleBegin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ar := AuthResultFromContext(ctx)
	if ar == nil || !ar.IsValid {
		writeJSONReject(w, classUnauthorized.reject("unauthorized"))
		return
	}
	req, man, ok := decodePackBegin(w, r, ctx)
	if !ok {
		return
	}
	snap := h.snapshot(ctx)
	windowSize, rej := packWindowSize(snap.Writes.BatchMaxItems)
	if rej != nil {
		writeJSONReject(w, rej)
		return
	}
	minWindows := (len(man.Blocks) + windowSize - 1) / windowSize

	// The scope/type/sensitivity gates before anything is written: a refused
	// scope costs no statement beyond the owner lookup.
	sens, rej, err := h.beginGates(ctx, ar, req, snap)
	if err != nil {
		internalError(w, ctx, "pack import begin: gate", err)
		return
	}
	if rej != nil {
		writeJSONReject(w, rej)
		return
	}
	windows := minWindows
	if req.Windows != nil {
		windows = *req.Windows
		if windows < minWindows || windows > len(man.Blocks) {
			writeJSONReject(w, classPackInvalid.reject(fmt.Sprintf(
				"begin: windows=%d is outside the valid range %d..%d for %d blocks of at most %d blocks per window",
				windows, minWindows, len(man.Blocks), len(man.Blocks), windowSize)))
			return
		}
	}

	res, err := store.BeginPackImport(ctx, h.pool, store.PackBeginInput{
		Scope:              req.Scope,
		Name:               man.Name,
		Version:            man.Version,
		ManifestSHA256:     man.ManifestSHA256,
		Manifest:           man.Blocks,
		WindowsTotal:       windows,
		BlocksExpected:     len(man.Blocks),
		Sensitivity:        string(sens.Value),
		AdoptNewIdentity:   req.AdoptNewIdentity,
		ConfirmVersionJump: req.ConfirmVersionJump,
		DryRun:             req.DryRun,
	})
	if rej := packImportStateReject(err, "begin"); rej != nil {
		writeJSONReject(w, rej)
		return
	}
	if err != nil {
		internalError(w, ctx, "pack import begin: open import", err)
		return
	}
	if res.Refusal != nil {
		writeBeginRefusal(w, req, man, res.Refusal)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":         true,
		"accepted":        true,
		"dry_run":         req.DryRun,
		"adopted":         res.Adopted,
		"pack_uuid":       res.UUID,
		"pack_name":       man.Name,
		"pack_version":    man.Version,
		"manifest_sha256": man.ManifestSHA256,
		"scope":           req.Scope,
		"sensitivity":     string(sens.Value),
		"blocks":          len(man.Blocks),
		"window_size":     windowSize,
		"windows":         windows,
	})
}

// packWindowSize is the effective window: the smaller of the format's cap and
// the store's batch cap. A batch cap of 0 switches batches off, and an import
// writes its windows through the same budget — so it is refused, never clamped
// to a value the operator's config does not allow.
func packWindowSize(batchMaxItems int) (int, *writeReject) {
	if batchMaxItems <= 0 {
		return 0, classPackInvalid.reject(
			"begin: writes.batch_max_items is 0 — the import writes its windows through the batch cap, so it is switched off with it")
	}
	if batchMaxItems < maxPackWindowBlocks {
		return batchMaxItems, nil
	}
	return maxPackWindowBlocks, nil
}

// HandleWindow is POST /api/pack/import/window: verify the window against the
// manifest begin stored, then write it in one transaction with the budget
// booked per block. Each step below is a helper, so the handler reads as the
// protocol it is: request → open import → window bounds → verify → write.
func (h *PackImportHandler) HandleWindow(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)
	ar := AuthResultFromContext(ctx)
	if ar == nil || !ar.IsValid {
		writeJSONReject(w, classUnauthorized.reject("unauthorized"))
		return
	}
	req, ok := packWindowRequestOf(w, r, reqID)
	if !ok {
		return
	}
	imp, ok := h.openWindowImport(ctx, w, ar, req.PackUUID)
	if !ok {
		return
	}
	snap := h.snapshot(ctx)
	windowSize, rej := packWindowSize(snap.Writes.BatchMaxItems)
	if rej != nil {
		writeJSONReject(w, rej)
		return
	}
	if rej := packWindowBounds(req, imp, windowSize); rej != nil {
		writeJSONReject(w, rej)
		return
	}
	// The sensitivity is bound to begin (migration 205): a window that names
	// another level is 409 import_state and writes nothing; a window that omits
	// it takes the level begin stored — never the instance default. ONE stored
	// level means the blocks of one import cannot silently drift to a different
	// audience mid-import.
	if req.Sensitivity != "" && req.Sensitivity != imp.Sensitivity {
		writeJSONReject(w, classImportState.reject(fmt.Sprintf(
			"window: sensitivity %q differs from the level begin stored (%q)", req.Sensitivity, imp.Sensitivity)))
		return
	}
	windowSens := imp.Sensitivity
	if windowSens == "" {
		windowSens = "credentials" // no stored level (raw INSERT): fail-closed default
	}
	sens, msg := storeSensitivity("", windowSens)
	if msg != "" {
		internalError(w, ctx, "pack import window: stored sensitivity invalid", errors.New(msg))
		return
	}
	sens.Manual = true
	fsys, entries, inManifest, msg := packWindowFiles(imp, req.Blocks)
	if msg != "" {
		writeJSONReject(w, classPackInvalid.reject(msg))
		return
	}
	rep, err := packfmt.VerifyWindow(fsys, entries)
	if err != nil {
		slog.Warn("pack import window: verifier error", "error", err, "request_id", reqID)
		writeJSONReject(w, classPackInvalid.reject("window: the block files are unreadable"))
		return
	}
	if !rep.OK() {
		writeJSONReject(w, classPackInvalid.reject(packImportFindings(fmt.Sprintf("window %d", req.Window), rep)))
		return
	}
	blocks, err := packWindowImportBlocks(req.Blocks, inManifest, imp.Scope)
	if err != nil {
		// VerifyWindow judged the same bytes and found no finding; a parse
		// error here can only be a verifier/drift, never input.
		internalError(w, ctx, "pack import window: frontmatter drift", err)
		return
	}
	mark := store.PackMark{
		Name: imp.Name, UUID: imp.UUID, Version: imp.Version, ManifestSHA256: imp.ManifestSHA256,
	}
	results, err := store.ImportBlocks(ctx, h.pool, mark, sens, blocks, imp.Manifest,
		&store.WriteBudget{APIKeyID: ar.ApiKeyID, Limit: snap.Query.RateLimitWrite})
	if rej := packImportBudgetReject(err); rej != nil {
		writeJSONReject(w, rej)
		return
	}
	if rej := packImportStateReject(err, "window"); rej != nil {
		writeJSONReject(w, rej)
		return
	}
	if errors.Is(err, store.ErrPackImportSlotLost) {
		writeJSONReject(w, classWriteConflict.reject(
			"window: a block slot changed while the window was written — nothing was written, send the window again"))
		return
	}
	if err != nil {
		internalError(w, ctx, "pack import window: write", err)
		return
	}
	done, err := store.MarkWindowDone(ctx, h.pool, imp.UUID)
	if rej := packImportStateReject(err, "window"); rej != nil {
		// The blocks are committed; the counter could not move because every
		// window is already in (a duplicate window, or a concurrent one).
		writeJSONReject(w, rej.prefixed("window: the blocks were written, but "))
		return
	}
	if err != nil {
		internalError(w, ctx, "pack import window: count window", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":       true,
		"pack_uuid":     imp.UUID,
		"window":        req.Window,
		"windows_done":  done,
		"windows_total": imp.WindowsTotal,
		"results":       packWindowAnswer(results),
	})
}

// packWindowRequestOf decodes the window body and checks the identity's shape.
// ok false means the caller already answered.
func packWindowRequestOf(w http.ResponseWriter, r *http.Request, reqID string) (packWindowRequest, bool) {
	var req packWindowRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeHouseTooLarge(w, r, tooLarge.Limit)
			return req, false
		}
		slog.Warn("pack import window: invalid request body", "error", err, "request_id", reqID)
		writeJSONReject(w, classInvalidBody.reject("Invalid request body"))
		return req, false
	}
	if !validUUID(req.PackUUID) {
		writeJSONReject(w, classInvalidBody.reject("window: pack_uuid is not a uuid"))
		return req, false
	}
	return req, true
}

// openWindowImport loads the import a window addresses and gates the scope
// first: one answer for a non-writer, a scope outside the caller's tenant
// an unknown pack_uuid, a finished import, or a key that may not
// write the scope all answer 403 scope_denied with the same message (no
// 409-vs-403 oracle about whether a pack_uuid exists or whether its
// import is open). Only a caller allowed to write the scope learns that the
// import is not open (409 import_state).
func (h *PackImportHandler) openWindowImport(ctx context.Context, w http.ResponseWriter,
	ar *auth.AuthResult, uuid string,
) (store.PackImport, bool) {
	imp, found, err := store.LoadPackImport(ctx, h.pool, uuid)
	if err != nil {
		internalError(w, ctx, "pack import window: load import", err)
		return imp, false
	}
	allowed := false
	if found && contains(writableBlockScopes(ar), imp.Scope) {
		allowed, err = packScopeTenantAllowed(ctx, h.pool, ar, imp.Scope)
		if err != nil {
			internalError(w, ctx, "pack import window: scope owner", err)
			return imp, false
		}
	}
	if !found || !allowed {
		writeJSONReject(w, classScopeDenied.reject("Cannot write to requested scope"))
		return imp, false
	}
	if imp.State != store.PackImportOpen {
		writeJSONReject(w, classImportState.reject(
			"window: no open import for this pack_uuid — run begin first (an import that finished is complete and needs no window)"))
		return imp, false
	}
	return imp, true
}

// packWindowBounds checks the window index and the block count against what
// begin planned and what the batch cap allows.
func packWindowBounds(req packWindowRequest, imp store.PackImport, windowSize int) *writeReject {
	if req.Window < 0 || req.Window >= imp.WindowsTotal {
		return classImportState.reject(fmt.Sprintf(
			"window: window %d does not exist — this import has windows 0..%d", req.Window, imp.WindowsTotal-1))
	}
	if len(req.Blocks) == 0 {
		return classMissingFields.reject("blocks: a window needs at least one block")
	}
	if len(req.Blocks) > windowSize {
		return classSizeCap.reject(fmt.Sprintf(
			"blocks: %d blocks exceed this import's window size of %d (min of writes.batch_max_items and %d)",
			len(req.Blocks), windowSize, maxPackWindowBlocks))
	}
	return nil
}

// packWindowFiles builds the fs.FS the verifier sees and the manifest entries
// it judges them against. The manifest begin stored is the ONLY list a window
// may write from: a file it does not list, or one sent twice, is refused with
// the same 422 as every other pack defect.
func packWindowFiles(imp store.PackImport, sent []packWindowBlock) (packWindowFS, []packfmt.ManifestEntry, map[string]string, string) {
	inManifest := make(map[string]string, len(imp.Manifest))
	for _, e := range imp.Manifest {
		inManifest[e.File] = e.SHA256
	}
	fsys := make(packWindowFS, len(sent))
	entries := make([]packfmt.ManifestEntry, 0, len(sent))
	seen := make(map[string]bool, len(sent))
	for _, b := range sent {
		if b.File == "" {
			return nil, nil, nil, "window: a block without a file name"
		}
		sha, ok := inManifest[b.File]
		if !ok {
			return nil, nil, nil, fmt.Sprintf("window: %q is not in the manifest begin accepted", b.File)
		}
		if seen[b.File] {
			return nil, nil, nil, fmt.Sprintf("window: %q is sent twice", b.File)
		}
		seen[b.File] = true
		fsys[b.File] = []byte(b.Content)
		entries = append(entries, packfmt.ManifestEntry{File: b.File, SHA256: sha})
	}
	return fsys, entries, inManifest, ""
}

// packWindowImportBlocks turns the verified bytes into the store's writes: the
// frontmatter the verifier accepted, the manifest's hash, the import's scope.
func packWindowImportBlocks(sent []packWindowBlock, inManifest map[string]string, scope string) ([]store.ImportBlock, error) {
	blocks := make([]store.ImportBlock, 0, len(sent))
	for _, b := range sent {
		fm, content, err := packfmt.ParseFrontmatter([]byte(b.Content))
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, store.ImportBlock{
			File: b.File, SHA256: inManifest[b.File], PackID: fm.ID,
			Category: fm.Category, Title: fm.Title, Content: string(content), Tags: fm.Tags,
			Scope: scope,
		})
	}
	return blocks, nil
}

// packWindowAnswer renders one block's outcome: the action, the row for
// created/updated, the existing id for unchanged, the reason for refused.
func packWindowAnswer(results []store.ImportResult) []map[string]any {
	answers := make([]map[string]any, len(results))
	for i, res := range results {
		a := map[string]any{"file": res.File, "action": res.Action}
		switch res.Action {
		case store.ImportRefused:
			a["reason"] = res.Reason
		case store.ImportUnchanged:
			a["existing_id"] = res.ExistingID
		default:
			a["block"] = res.Block
		}
		answers[i] = a
	}
	return answers
}

// HandleFinish is POST /api/pack/import/finish: complete when every window is
// in AND the store, read in the SAME transaction as the complete UPDATE, holds
// blocks_expected blocks of this pack version — otherwise incomplete, with the
// numbers that say why. 200 either way: an incomplete import is a true answer,
// not a refusal. The count, the verdict and the
// complete UPDATE are one store transaction bound to manifest_sha256,
// pack_version and windows_done.
func (h *PackImportHandler) HandleFinish(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ar := AuthResultFromContext(ctx)
	if ar == nil || !ar.IsValid {
		writeJSONReject(w, classUnauthorized.reject("unauthorized"))
		return
	}
	req, ok := packFinishRequestOf(w, r, ctx)
	if !ok {
		return
	}
	imp, found, err := store.LoadPackImport(ctx, h.pool, req.PackUUID)
	if err != nil {
		internalError(w, ctx, "pack import finish: load import", err)
		return
	}
	// Scope gate FIRST and ONE answer: an unknown uuid, a
	// foreign tenant's scope and a non-writable scope all answer 403
	// scope_denied with the same message; only a writer of its own tenant's
	// scope learns the import's state.
	allowed := false
	if found && contains(writableBlockScopes(ar), imp.Scope) {
		allowed, err = packScopeTenantAllowed(ctx, h.pool, ar, imp.Scope)
		if err != nil {
			internalError(w, ctx, "pack import finish: scope owner", err)
			return
		}
	}
	if !found || !allowed {
		writeJSONReject(w, classScopeDenied.reject("Cannot write to requested scope"))
		return
	}
	res, err := store.FinishPackImport(ctx, h.pool, store.PackFinishInput{
		UUID: imp.UUID, Scope: imp.Scope,
		ManifestSHA256: imp.ManifestSHA256, Version: imp.Version,
		WindowsDone: imp.WindowsDone,
	})
	if rej := packImportStateReject(err, "finish"); rej != nil {
		writeJSONReject(w, rej)
		return
	}
	if err != nil {
		internalError(w, ctx, "pack import finish: complete", err)
		return
	}
	if !res.Found {
		writeJSONReject(w, classScopeDenied.reject("Cannot write to requested scope"))
		return
	}
	writeJSON(w, http.StatusOK, packFinishAnswer(res))
}

// packFinishRequestOf decodes the finish body and checks the uuid shape.
func packFinishRequestOf(w http.ResponseWriter, r *http.Request, ctx context.Context) (packFinishRequest, bool) {
	reqID := RequestIDFromContext(ctx)
	var req packFinishRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeHouseTooLarge(w, r, tooLarge.Limit)
			return req, false
		}
		slog.Warn("pack import finish: invalid request body", "error", err, "request_id", reqID)
		writeJSONReject(w, classInvalidBody.reject("Invalid request body"))
		return req, false
	}
	if !validUUID(req.PackUUID) {
		writeJSONReject(w, classInvalidBody.reject("finish: pack_uuid is not a uuid"))
		return req, false
	}
	return req, true
}

// packFinishAnswer renders the store's finish verdict. The answer's state is
// the VERDICT of this call (complete/incomplete), not the row's own column:
// an operator reads "incomplete" and knows the pack is not in the store yet.
func packFinishAnswer(res store.PackFinishResult) map[string]any {
	archivedAnswer := make([]map[string]any, 0, len(res.Archived))
	for _, a := range res.Archived {
		archivedAnswer = append(archivedAnswer, map[string]any{
			"id": a.ID, "category": a.Category, "title": a.Title, "pack_id": a.PackID,
		})
	}
	state := "incomplete"
	if res.Complete {
		state = store.PackImportComplete
	}
	answer := map[string]any{
		"success":         true,
		"pack_uuid":       res.UUID,
		"pack_name":       res.Name,
		"pack_version":    res.Version,
		"scope":           res.Scope,
		"state":           state,
		"windows_done":    res.WindowsDone,
		"windows_total":   res.WindowsTotal,
		"blocks_present":  res.Present,
		"blocks_expected": res.BlocksExpected,
		"blocks_archived": len(res.Archived),
		"archived":        archivedAnswer,
	}
	if !res.Complete {
		answer["reason"] = packImportIncompleteReason(res)
	}
	return answer
}

// packImportIncompleteReason names what is missing, in the order finish
// checks it.
func packImportIncompleteReason(res store.PackFinishResult) string {
	if res.WindowsDone < res.WindowsTotal {
		return fmt.Sprintf("%d of %d windows are missing", res.WindowsTotal-res.WindowsDone, res.WindowsTotal)
	}
	return fmt.Sprintf("%d of %d blocks of this pack version are in the store (%d were refused or never sent)",
		res.Present, res.BlocksExpected, res.BlocksExpected-res.Present)
}

// packImportStateReject renders the store's state refusals: an import that is
// not open, every window already delivered, or a pack identity bound to
// another (scope, name). nil for any other error.
func packImportStateReject(err error, step string) *writeReject {
	if err == nil {
		return nil
	}
	if errors.Is(err, store.ErrPackImportState) {
		return classImportState.reject(fmt.Sprintf(
			"%s: the import is not in a state this step can use — no open import, every window already delivered, "+
				"or a pack identity bound to another scope", step))
	}
	// Only the import identity constraint names an identity mismatch. A 23505
	// of the block slot index (parking/writing) is NOT an identity conflict —
	// store.ImportBlocks maps it to ErrPackImportSlotLost (409 write_conflict)
	// and leaves any other unique violation to the error path.
	const packImportsIdentityIndex = "uq_pack_imports_identity"
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == packImportsIdentityIndex {
		return classPackIdentityMismatch.reject(fmt.Sprintf(
			"%s: a pack with this name and version already has an import under another identity — "+
				"an operator must decide with --adopt-new-identity", step))
	}
	return nil
}

// packImportBudgetReject renders the write budget's refusal as the batch
// surfaces do (429), nil for any other error.
func packImportBudgetReject(err error) *writeReject {
	var over *store.WriteBudgetError
	if !errors.As(err, &over) {
		return nil
	}
	return classRateLimit.reject(fmt.Sprintf(
		"Rate limit exceeded: max %d writes per 60 seconds — this window writes %d blocks and %d writes of the window are used",
		over.Limit, over.Writes, over.Used))
}

// validUUID reports whether s is a canonical uuid. The import addresses its
// row by pack_uuid, and a malformed one would reach the statement as a 22P02.
func validUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !isHexDigit(c) {
				return false
			}
		}
	}
	return true
}

// isHexDigit is one nibble of a uuid's hex spelling.
func isHexDigit(c rune) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}
