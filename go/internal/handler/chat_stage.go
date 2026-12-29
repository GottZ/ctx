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

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/chat"
	"github.com/GottZ/ctx/internal/store"
)

// stageOriginChat is the origin of a stage of the web chat (PendingWrite.Origin).
const stageOriginChat = "chat"

type chatStageRunner struct {
	pool       *pgxpool.Pool
	cfg        ConfigStore
	blocktypes *blocktype.Registry
}

// StageWrite implements chat.StageRunner. The AuthResult travels in ctx (the
// request context flows from HandleStream through the engine into the tools);
// a missing identity is an infrastructural error, never a silent default
// (fail-closed, the T07 pattern).
//
// level is what the conversation adds to the write's own level (issue #750):
// the block ends at the higher of the two, a new one and one the write
// overwrites alike (store.SensitivityWrite.Floor). The card says which.
func (s *chatStageRunner) StageWrite(ctx context.Context, level chat.StageLevel, category, title, content string, tags []string, metadata map[string]any) (*chat.StagedWrite, string, error) {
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

	// The chat tool carries no scope/type input (storeToolDef): scope resolves
	// to the key's home_scope, type stays auto-classify — the model steers
	// neither. The gates' sensitivity is the settings default + detector; the
	// conversation's comes on top of it below.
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
	stored, err := store.LiveBlockLevel(ctx, s.pool, category, title, res.WriteScope)
	if err != nil {
		logRequestError(ctx, "chat: stage store base read failed", "error", err, "request_id", reqID)
		return nil, "", err
	}
	// What the card shows beside the model's text (chat.StagedWrite.TargetSensitivity).
	shown := cmp.Or(stored, backends.SensPublic)
	if res.Sens.Detector {
		shown = backends.SensCredentials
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
		SensitivityFloor:  string(level.Floor()),
		ChatSession:       level.Session,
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
	pw, err := stageWithIntent(ctx, s.pool, budget, 1, func(tx pgx.Tx) (*store.PendingWrite, error) {
		return store.StagePendingWriteTx(ctx, tx, ar.ApiKeyID, res.WriteScope, "store", stageOriginChat, canonical, hash, ttl)
	})
	if rej := updateBudgetReject(err); rej != nil {
		return nil, rej.Msg, nil
	}
	if rej := requestKeyGoneReject(err); rej != nil {
		return nil, rej.Msg, nil // the key was deleted while the request ran (issue #555)
	}
	if err != nil {
		logRequestError(ctx, "chat: stage pending write failed", "error", err, "write_outcome", writeOutcome(err), "request_id", reqID)
		return nil, "", err
	}

	card := &chat.StagedWrite{
		PayloadHash:       hash,
		Op:                "store",
		Scope:             res.WriteScope,
		Category:          category,
		Title:             title,
		ContentPreview:    previewOf(content),
		ContentChars:      len(content),
		ExpiresAt:         pw.ExpiresAt,
		TargetSensitivity: string(shown),
	}
	setCardLevel(card, res.Sens.OwnLevel(stored), level)
	return card, "", nil
}

// setCardLevel puts the level of a staged write on its card: own is the level
// the write has without the conversation it was written from (issue #750). A
// higher level the model named counts as the write's own.
func setCardLevel(card *chat.StagedWrite, own backends.Sensitivity, level chat.StageLevel) {
	if level.Named != "" {
		own = backends.MaxSensitivity(own, level.Named)
	}
	with := backends.MaxSensitivity(own, level.Floor())
	card.Sensitivity = string(with)
	if with != own {
		card.SensitivityWithout = string(own)
	}
}

// stagedFloor is the level the confirm of the staged write cw leaves its block
// at at least (issue #750), and the one place that decides it: for a write
// staged in the web chat the higher of the level its card bound and the level
// its conversation has reached since, credentials where one of the two is not
// known (a card of a release before the floor, a conversation that was
// deleted). "" for every other write: no other surface has a conversation.
func stagedFloor(ctx context.Context, pool *pgxpool.Pool, pw *store.PendingWrite, cw store.CanonicalWrite) (backends.Sensitivity, error) {
	if pw.Origin != stageOriginChat {
		return "", nil
	}
	if cw.ChatSession == "" {
		return backends.SensCredentials, nil
	}
	now, err := store.SessionLevel(ctx, pool, cw.ChatSession)
	if err != nil {
		return "", err
	}
	return backends.MaxSensitivity(backends.Sensitivity(cw.SensitivityFloor), now), nil
}

// StageUpdate implements chat.StageRunner for field-level updates (D-W6c).
// Mirrors the MCP stage branch (mcpStageUpdate): write rate limit (staging is
// write intent), resolve within writableBlockScopes, size limits, then the
// D1-M3 TOCTOU pin — the target's updated_at at stage time, hash-bound via
// CanonicalWrite.BaseUpdatedAt. Deliberately NO credentials detector: the
// update EXECUTE path (store.UpdateBlock, REST parity) applies none either —
// the staged card must promise exactly what the confirm will do (D1-M2).
//
// level raises the block to the level of the conversation and never lowers it
// (issue #750, StageWrite), whichever of the fields the update names: the model
// wrote each of them from that conversation.
func (s *chatStageRunner) StageUpdate(ctx context.Context, level chat.StageLevel, id string, category, title, content *string, tags []string, metadata map[string]any) (*chat.StagedWrite, string, error) {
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

		SensitivityFloor: string(level.Floor()),
		ChatSession:      level.Session,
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
	pw, err := stageWithIntent(ctx, s.pool, budget, 1, func(tx pgx.Tx) (*store.PendingWrite, error) {
		return store.StagePendingWriteTx(ctx, tx, ar.ApiKeyID, block.Scope, "update", stageOriginChat, canonical, hash, ttl)
	})
	if rej := updateBudgetReject(err); rej != nil {
		return nil, rej.Msg, nil
	}
	if rej := requestKeyGoneReject(err); rej != nil {
		return nil, rej.Msg, nil // the key was deleted while the request ran (issue #555)
	}
	if err != nil {
		logRequestError(ctx, "chat: stage pending update failed", "error", err, "write_outcome", writeOutcome(err), "request_id", reqID)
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
	card := &chat.StagedWrite{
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
	}
	setCardLevel(card, backends.Sensitivity(block.Sensitivity), level)
	return card, "", nil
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
