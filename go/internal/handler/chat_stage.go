// F6-C6 D-W6b: the chat surface's StageRunner. The ctx web chat is itself a
// harness WITHOUT an own gating layer (DECISIONS §Klarstellung D-E1/E2) and
// runs the smallest model — so EVERY chat-initiated write is staged
// (default-confirm by birth, independent of the per-key confirm_writes flag);
// the ConfirmCard in the SPA is this harness's human-in-the-loop mechanism.
//
// The runner is the QueryRunner injection pattern (chat.go): the chat package
// cannot import handler (import cycle), so the handler hands this
// implementation into the executor. It reuses the exact direct-path building
// blocks — runStageWriteGates (stage_gates.go, D-W2) → store.CanonicalWrite
// from the POST-GATE result (the hash binds the resolved scope and
// post-detector sensitivity) → store.StagePendingWrite (089, origin 'chat').
package handler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/chat"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
)

type chatStageRunner struct {
	pool       *pgxpool.Pool
	cfg        ConfigStore
	blocktypes *blocktype.Registry
}

// StageWrite implements chat.StageRunner. The AuthResult travels in ctx (the
// request context flows from HandleStream through the engine into the tools);
// a missing identity is an infrastructural error, never a silent default
// (fail-closed, the T07 pattern).
func (s *chatStageRunner) StageWrite(ctx context.Context, category, title, content string, tags []string, metadata map[string]any) (*chat.StagedWrite, string, error) {
	ar := AuthResultFromContext(ctx)
	if ar == nil || !ar.IsValid {
		return nil, "", errors.New("chat stage: no resolved auth identity")
	}
	reqID := RequestIDFromContext(ctx)
	// Issue #519: a NUL the model wrote into an argument is refused as the
	// HTTP and MCP surfaces refuse it — before any statement, model-visible.
	if f := updateNULField(store.UpdateBlockData{Category: &category, Title: &title, Content: &content, Tags: tags, Metadata: metadata}); f != "" {
		return nil, f + " " + nulFieldMessage, nil
	}

	var set *blocktype.Set
	if s.blocktypes != nil {
		set = s.blocktypes.SnapshotForRequest(ctx)
	}
	var defaultSens backends.Sensitivity
	var ttl time.Duration
	if s.cfg != nil {
		snap := s.cfg.SnapshotForRequest(ctx)
		defaultSens = snap.Pool.DefaultBlockSensitivity
		ttl = snap.Writes.ConfirmTTL
	}

	// The chat tool carries no scope/type/sensitivity input (storeToolDef):
	// scope resolves to the key's home_scope, sensitivity to the settings
	// default + detector, type stays auto-classify — the model steers none.
	res, rej := runStageWriteGates(ctx, s.pool, set, ar, storeRequest{
		Category: category,
		Title:    title,
		Content:  content,
		Tags:     tags,
		Metadata: metadata,
	}, defaultSens, s.cfg, reqID)
	if rej != nil {
		return nil, rej.Msg, nil
	}

	cw := store.CanonicalWrite{
		Op:                "store",
		Scope:             res.WriteScope,
		Category:          category,
		Title:             title,
		Content:           content,
		Tags:              tags,
		Metadata:          res.Metadata,
		Sensitivity:       string(res.Sens.Value),
		SensitivityManual: res.Sens.Manual,
		SensitivityDetect: res.Sens.Detector,
	}
	hash, canonical, err := cw.PayloadHash()
	if err != nil {
		slog.Error("chat: canonicalize staged write failed", "error", err, "request_id", reqID)
		return nil, "", err
	}
	// The write intent is booked with the card, in the stage's transaction
	// (stageWithIntent), as the update stage does (issue #519).
	budget, err := updateWriteBudget(ctx, s.pool, s.cfg, ar)
	if err != nil {
		logRequestError(ctx, "chat: stage write budget read error", "error", err, "request_id", reqID)
		return nil, "", err
	}
	pw, err := stageWithIntent(ctx, s.pool, budget, func(q pgxdb.Rower) (*store.PendingWrite, error) {
		return store.StagePendingWrite(ctx, q, ar.ApiKeyID, res.WriteScope, "store", "chat", canonical, hash, ttl)
	})
	if rej := updateBudgetReject(err); rej != nil {
		return nil, rej.Msg, nil
	}
	if rej := requestKeyGoneReject(err); rej != nil {
		return nil, rej.Msg, nil // the key was deleted while the request ran (issue #555)
	}
	if err != nil {
		logRequestError(ctx, "chat: stage pending write failed", "error", err, "write_outcome", statementOutcome(err), "request_id", reqID)
		return nil, "", err
	}

	return &chat.StagedWrite{
		PayloadHash:    hash,
		Op:             "store",
		Scope:          res.WriteScope,
		Category:       category,
		Title:          title,
		Sensitivity:    string(res.Sens.Value),
		ContentPreview: previewOf(content),
		ContentChars:   len(content),
		ExpiresAt:      pw.ExpiresAt,
	}, "", nil
}

// StageUpdate implements chat.StageRunner for field-level updates (D-W6c).
// Mirrors the MCP stage branch (mcpStageUpdate): write rate limit (staging is
// write intent), resolve within writableBlockScopes, size limits, then the
// D1-M3 TOCTOU pin — the target's updated_at at stage time, hash-bound via
// CanonicalWrite.BaseUpdatedAt. Deliberately NO credentials detector: the
// update EXECUTE path (store.UpdateBlock, REST parity) applies none either —
// the staged card must promise exactly what the confirm will do (D1-M2).
func (s *chatStageRunner) StageUpdate(ctx context.Context, id string, category, title, content *string, tags []string, metadata map[string]any) (*chat.StagedWrite, string, error) {
	ar := AuthResultFromContext(ctx)
	if ar == nil || !ar.IsValid {
		return nil, "", errors.New("chat stage: no resolved auth identity")
	}
	reqID := RequestIDFromContext(ctx)

	data := store.UpdateBlockData{Category: category, Title: title, Content: content, Tags: tags, Metadata: metadata}
	fields := make([]string, 0, 5)
	if category != nil {
		fields = append(fields, "category")
	}
	if title != nil {
		fields = append(fields, "title")
	}
	if content != nil {
		fields = append(fields, "content")
	}
	if tags != nil {
		fields = append(fields, "tags")
	}
	if metadata != nil {
		fields = append(fields, "metadata")
	}
	if len(fields) == 0 {
		return nil, "nothing to update — provide at least one of category, title, content, tags, metadata", nil
	}
	if msg := stageUpdateShapeReject(id, data); msg != "" {
		return nil, msg, nil
	}
	// I7 claim gates, the call the MCP update twin makes for an update without
	// a type (W01-2a Nachbesserung, review finding #2 — blocker): this runner
	// had none, so a chat-staged move into a reserved category was written by
	// the confirm.
	// The chat surface is a harness WITHOUT its own gating layer running the
	// smallest model (file header), which makes a missing gate here worse than
	// anywhere else, not better. The tool carries no `type` (chat/tools.go
	// updateToolDef), so that arm is inert.
	if rej := claimReject(nil, strOrEmpty(data.Category), "", "", data.Metadata); rej != nil {
		return nil, rej.Msg, nil
	}

	var ttl time.Duration
	if s.cfg != nil {
		ttl = s.cfg.SnapshotForRequest(ctx).Writes.ConfirmTTL
	}
	// The write budget is counted and spent with the stage, in its
	// transaction (stageWithIntent, issue #519).

	resolvedID, _, err := store.ResolveBlockID(ctx, s.pool, id, writableBlockScopes(ar), nil)
	if err != nil {
		return nil, fmt.Sprintf("cannot resolve block id: %v", err), nil
	}
	if resolvedID == "" {
		return nil, "Block not found (or not in a writable scope of this key)", nil
	}
	// TOCTOU pin (D1-M3): read through the SAME write-eligible filter the
	// execute will use, capture updated_at as the base fingerprint.
	// nil type set (V-11): a TOCTOU fingerprint, not a read answer.
	block, err := store.GetBlock(ctx, s.pool, nil, resolvedID, writableBlockScopes(ar), nil)
	if err != nil {
		logRequestError(ctx, "chat: stage update base read failed", "error", err, "block_id", resolvedID, "request_id", reqID)
		return nil, "", err
	}
	if block == nil {
		return nil, "Block not found (or not in a writable scope of this key)", nil
	}
	// No card for an update of a derivative, which the confirm cannot execute
	// (issue #275, the MCP update stage's check), or that would leave the
	// block over its bounds (issue #569).
	if rej := cmp.Or(derivativeTargetReject(block), sizeCapReject(store.CheckUpdateBounds(ctx, block, data))); rej != nil {
		return nil, rej.Msg, nil
	}

	cw := store.CanonicalWrite{
		Op:            "update",
		ID:            resolvedID,
		Scope:         block.Scope,
		Category:      strOrEmpty(category),
		Title:         strOrEmpty(title),
		Content:       strOrEmpty(content),
		Tags:          tags,
		Metadata:      metadata,
		UpdateFields:  fields,
		BaseUpdatedAt: block.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
	hash, canonical, err := cw.PayloadHash()
	if err != nil {
		slog.Error("chat: canonicalize staged update failed", "error", err, "request_id", reqID)
		return nil, "", err
	}
	budget, err := updateWriteBudget(ctx, s.pool, s.cfg, ar)
	if err != nil {
		logRequestError(ctx, "chat: stage write budget read error", "error", err, "request_id", reqID)
		return nil, "", err
	}
	pw, err := stageWithIntent(ctx, s.pool, budget, func(q pgxdb.Rower) (*store.PendingWrite, error) {
		return store.StagePendingWrite(ctx, q, ar.ApiKeyID, block.Scope, "update", "chat", canonical, hash, ttl)
	})
	if rej := updateBudgetReject(err); rej != nil {
		return nil, rej.Msg, nil
	}
	if rej := requestKeyGoneReject(err); rej != nil {
		return nil, rej.Msg, nil // the key was deleted while the request ran (issue #555)
	}
	if err != nil {
		logRequestError(ctx, "chat: stage pending update failed", "error", err, "write_outcome", statementOutcome(err), "request_id", reqID)
		return nil, "", err
	}

	preview := ""
	previewChars := 0
	if content != nil {
		preview = previewOf(*content)
		previewChars = len(*content)
	}
	// The card shows what the confirm will DO, not what the block is today
	// (W01-2a Nachbesserung, review finding #2): on a category or title move
	// it showed block.Category/block.Title — the OLD values — so the human
	// approved a move that was invisible on the card. The ConfirmCard IS this
	// harness's human-in-the-loop mechanism; a card that hides the change is
	// the mechanism failing quietly. Unchanged fields still show the current
	// value, which is what makes the card readable at all.
	cardCategory, cardTitle := block.Category, block.Title
	if category != nil {
		cardCategory = *category
	}
	if title != nil {
		cardTitle = *title
	}
	return &chat.StagedWrite{
		PayloadHash:    hash,
		Op:             "update",
		Scope:          block.Scope,
		Category:       cardCategory,
		Title:          cardTitle,
		ContentPreview: preview,
		ContentChars:   previewChars,
		ExpiresAt:      pw.ExpiresAt,
		TargetID:       resolvedID,
		UpdateFields:   cw.UpdateFields,
		// The card above carries the target's category/title/scope: the
		// tool outcome inherits the target's sensitivity (§9h).
		TargetSensitivity: block.Sensitivity,
	}, "", nil
}

// previewOf bounds the card preview (display only — the authoritative payload
// is server-held; rune-safe cut).
func previewOf(content string) string {
	const max = 280
	r := []rune(content)
	if len(r) <= max {
		return content
	}
	return string(r[:max]) + "…"
}

// stageUpdateShapeReject is the refusal of a staged update's values before
// any statement: a NUL character in the id or a field (issue #519, the
// refusal StageWrite gives), then the size caps.
func stageUpdateShapeReject(id string, data store.UpdateBlockData) string {
	if strings.ContainsRune(id, 0) {
		return "id " + nulFieldMessage
	}
	if f := updateNULField(data); f != "" {
		return f + " " + nulFieldMessage
	}
	return blockSizeLimit(strOrEmpty(data.Category), strOrEmpty(data.Title), strOrEmpty(data.Content), data.Tags)
}
