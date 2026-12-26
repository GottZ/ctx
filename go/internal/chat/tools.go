// tools.go — server-side web-chat harness (F6-C3/G36).
// Part of ctx by GottZ and Damien Moon — The memory your LLM pretends to have.
//
// Source: https://github.com/GottZ/ctx
//
// tools.go is the read-only tool registry + executor. Every tool runs under the
// session's read_scopes snapshot (the handler passes it in); ctx_query delegates
// to the QueryHandler through an injected QueryRunner (the chat package never
// imports handler — that would be an import cycle). Each result is annotated
// with max(sensitivity of the blocks it carries) so the engine can raise the
// session HWM before the next model call (design 06 §2.3/§3.7).
package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/store"
)

// guardText neutralises one foreign-text field of a tool result BEFORE it is
// serialised (design/04 §4.4 row 9, wave H7).
//
// A tool result is prompt material: it becomes the tool message of the next
// model call (engine.go RunTurn), and every title/category/tag/content in it
// was written by somebody else (§1.3). mustJSON alone is not the guard it looks
// like — it stops a quote break-out and it kills the Anthropic turn-marker FORM
// (a real newline becomes the two characters \ and n), but the ChatML opener
// "<|" survives JSON string escaping untouched (§2.5-e). encoding/json's
// HTML-escaping default currently renders '<' as the escape sequence
// backslash-u-003c and hides that — which makes the situation worse, not
// better: the property then rests on an encoder default that a routine
// json.Encoder + SetEscapeHTML(false) drops without a review flag (measured
// both ways in tool_result_guard_test.go). guardText puts it in the field
// itself, where no serialiser choice can undo it.
//
// Neutralize ONLY — never ClampLine: inside a JSON string a newline is already
// inert (mustJSON escapes it), and clamping would rewrite legitimate block
// content that the model is meant to read back verbatim.
func guardText(s string) string {
	out, _ := promptguard.Neutralize(s)
	return out
}

// guardTexts is the slice form (tag lists). It preserves nil-ness: a nil slice
// marshals to null and an empty one to [], and H7 must not change either shape.
func guardTexts(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = guardText(s)
	}
	return out
}

// QueryRunner runs a retrieval-only query under the given read-scopes and
// returns the ranked blocks. The handler (C4) implements it by delegating to
// the QueryHandler with an injected AuthResult (read_scopes = the session
// snapshot) via a responseRecorder; tests inject a scriptable fake. scope is
// the session OWNER's scope (sess.Scope): it becomes the delegated request's
// home scope, so the query's embed/rerank chains see the owner tenant's
// backends and run under its quota — the same binding the chat chain itself
// has (PoolProvider.ChatChain). level is the sensitivity of the query's text
// (Executor.At): no model gets it at less.
type QueryRunner interface {
	RunQuery(ctx context.Context, scope string, readScopes []string, level backends.Sensitivity, query string, limit int) (QueryResult, error)
}

// StagedWrite is the card payload of one staged chat write (F6-C6 D-W6b). It
// rides on the tool_result SSE event AND inside the persisted tool message
// content, so the ConfirmCard renders identically live and after a session
// reload. Never the full content — ContentPreview is display material, the
// authoritative payload is server-held (context_pending_writes, 089).
type StagedWrite struct {
	PayloadHash    string     `json:"payload_hash"`
	Op             string     `json:"op"` // 'store' | 'update' (D-W6c)
	Scope          string     `json:"scope"`
	Category       string     `json:"category"`
	Title          string     `json:"title"`
	// Sensitivity is the level the confirm leaves the block at, as of the
	// stage: the level this write would have by itself (the default or the
	// detector's for a new block, the stored one for a block that is there, a
	// higher one the model named), or the conversation's where that is higher
	// (StageLevel). SensitivityWithout is then the level by itself, "" when the
	// conversation raised nothing.
	Sensitivity        string `json:"sensitivity"`
	SensitivityWithout string `json:"sensitivity_without,omitempty"`
	ContentPreview string     `json:"content_preview"`
	ContentChars   int        `json:"content_chars"`
	ExpiresAt      *time.Time `json:"expires_at"` // nil = never (writes.confirm_ttl = 0)
	// Update form only (op 'update', D-W6c): the target block and the
	// authoritative field list the staged update writes (mirrors
	// CanonicalWrite.UpdateFields — the card shows WHAT will change).
	TargetID     string   `json:"target_id,omitempty"`
	UpdateFields []string `json:"update_fields,omitempty"`
	// TargetSensitivity is the level of what the card shows beside the model's
	// own text. Not serialised: it goes into the outcome's sensitivity. For an
	// update the target block's, as read by the stage runner's TOCTOU base
	// read, because the card carries the target's category, title and scope
	// (§9h). For a store that of the block it overwrites, whose level the card
	// names, or credentials where the detector fired; public for neither. ''
	// fails closed.
	TargetSensitivity string `json:"-"`
}

// StageLevel is what the level of a staged write is decided from (issue #750).
// The block ends at the highest of what the write would give it by itself,
// Conversation, Named and, when the confirm executes it, the level Session has
// reached by then. Nothing here lowers a level.
type StageLevel struct {
	// Session is the conversation the write was staged in.
	Session string
	// Conversation is the level of the model call that wrote the arguments
	// (Executor.At): they can carry any of what it was sent. "" is credentials.
	Conversation backends.Sensitivity
	// Named is the level the model asked for, "" for none.
	Named backends.Sensitivity
}

// Floor is the level the write must not leave its block below.
func (l StageLevel) Floor() backends.Sensitivity {
	if l.Named == "" {
		return backends.MaxSensitivity(l.Conversation)
	}
	return backends.MaxSensitivity(l.Conversation, l.Named)
}

// counted is out, the outcome of the write, at no less than the level the model
// named: it says what the text it wrote is, and the next model call is sent
// that text again, whether the write was staged or refused.
func (l StageLevel) counted(out ToolOutcome) ToolOutcome {
	if l.Named != "" {
		out.Sensitivity = backends.MaxSensitivity(out.Sensitivity, l.Named)
	}
	return out
}

// StageRunner stages a chat-initiated write (F6-C6 D-W6b). The chat surface is
// itself a harness WITHOUT its own gating layer (DECISIONS §Klarstellung
// D-E1/E2), so EVERY chat write is staged — default-confirm by birth,
// independent of the per-key confirm_writes flag; the ConfirmCard is this
// harness's human-in-the-loop mechanism. The handler implements it over the
// direct-path gate bundle (runStageWriteGates → CanonicalWrite →
// StagePendingWrite, origin 'chat') — the QueryRunner injection pattern: the
// chat package must not import handler (import cycle).
//
// reject != "" is a pre-stage gate rejection (model-visible, turn continues);
// err is infrastructural (DB down etc.).
type StageRunner interface {
	StageWrite(ctx context.Context, level StageLevel, category, title, content string, tags []string, metadata map[string]any) (staged *StagedWrite, reject string, err error)
	// StageUpdate stages a field-level block update (op 'update', D-W6c) with
	// the D1-M3 TOCTOU pin captured at stage time. nil pointer/slice/map =
	// field unchanged; a non-nil empty tags slice / metadata map is a clear
	// (the update_fields list, not value presence, is authoritative).
	StageUpdate(ctx context.Context, level StageLevel, id string, category, title, content *string, tags []string, metadata map[string]any) (staged *StagedWrite, reject string, err error)
}

// QueryResult is the retrieval-only outcome the QueryRunner hands back.
type QueryResult struct {
	Confidence string
	Blocks     []QueryBlock
}

// QueryBlock is one ranked block from a ctx_query delegation.
type QueryBlock struct {
	ID       string
	Title    string
	Category string
	Score    float64
	AgeDays  int
	Content  string
	// Untrusted and UntrustedOrigin are the query source's own fields (V-11,
	// issue #280): the block's type is marked retrieval.untrusted, or the block
	// was re-typed out of such a type. The tool result carries them as the
	// REST answer does (issue #295).
	Untrusted       bool
	UntrustedOrigin string
	// RerankRelevance is the query source's rerank_relevance (#764): the
	// cross-encoder's relevance, the value the confidence label reads when a
	// cross-encoder scored the sources. nil for a source it did not score.
	RerankRelevance *float64
}

// The trust fields every block row of the four read tools carries, named and
// omitted as on REST and MCP (docs/api.md, "Untrusted framing on read
// responses"): absent for a first-party block, so such a row is byte-identical
// to the row before issue #295. They are not guarded (H7): untrusted is
// derived from the turn's registry snapshot, and untrusted_origin is written
// only by the database trigger (migration 174), from the name of a registered
// type — a name a tenant may choose, but always of the registry's name format
// (blocktype nameFormat, lower-case letters, digits and "-"), which
// promptguard.Neutralize would leave as it is.

// EventBlock is the slim per-block reference carried in the tool_result SSE
// event (never the full content — that lives in the session API, §3.5).
type EventBlock struct {
	ID       string  `json:"id"`
	Title    string  `json:"title"`
	Category string  `json:"category"`
	Score    float64 `json:"score,omitempty"`
}

// ToolOutcome is one executed tool's result: the JSON string fed back to the
// model, its content sensitivity, and the metadata the engine forwards as a
// tool_result event. A tool error is OK=false with an {"error":…} content — it
// never aborts the turn (the model self-corrects, §3.7).
type ToolOutcome struct {
	Content     string
	Sensitivity backends.Sensitivity
	OK          bool
	DurationMs  int64
	Chars       int
	Truncated   bool
	Summary     string
	Blocks      []EventBlock
	// Staged is set by ctx_store only (D-W6b): the ConfirmCard payload the
	// engine forwards on the tool_result event. nil for every read tool.
	Staged *StagedWrite
}

// Executor runs the read-only tools. maxContentWindow is the ctx_get content
// window (CTX_WEBCHAT_TOOL_RESULT_MAX_CHARS) — a larger block is paged via the
// offset marker so it stays fully readable (§3.7).
type Executor struct {
	pool             *pgxpool.Pool
	query            QueryRunner
	stage            StageRunner // nil = ctx_store not offered (read-only executor)
	maxContentWindow int
	// searchTypes and leaveOutNeverRanked feed ctx_search's type exclusion
	// (store.SearchTypesExclude, search.leave_out_never_ranked, #342): the
	// turn's registry snapshot and the key out of the turn's config snapshot.
	// Unset (nil, false), ctx_search binds no exclusion, as before the key.
	searchTypes         *blocktype.Set
	leaveOutNeverRanked bool
	// workMemMaxKB is search.work_mem_max (store.SearchWorkMemMax); nil, the
	// unset executor, bounds nothing.
	workMemMaxKB *int64
	// floor is the sensitivity floor of the scopes of a result's blocks
	// (WithFloor, issue #750); nil applies none (an unwired executor).
	floor FloorFunc
	// level is the sensitivity of the tool calls' arguments, held what the
	// conversation holds them at, session the conversation they were written in
	// (At).
	level, held backends.Sensitivity
	session     string
}

// FloorFunc resolves the sensitivity floor of scopes, the scopes of the
// blocks one tool result carries: the floor applies to a block's stored
// level and its scope (config.ScopeFloor.Apply). An error leaves no floor to
// apply; the result then counts as credentials.
type FloorFunc func(ctx context.Context, scopes []string) (func(backends.Sensitivity, string) backends.Sensitivity, error)

// NewExecutor builds the tool executor. maxContentWindow <= 0 falls back to 8000.
func NewExecutor(pool *pgxpool.Pool, query QueryRunner, maxContentWindow int) *Executor {
	if maxContentWindow <= 0 {
		maxContentWindow = 8000
	}
	return &Executor{pool: pool, query: query, maxContentWindow: maxContentWindow}
}

// WithStage arms the ctx_store staging tool (D-W6b). A setter, not a
// constructor parameter: the read-only executor stays the default and every
// existing wiring keeps its exact behaviour (D3-m1).
func (ex *Executor) WithStage(stage StageRunner) *Executor {
	ex.stage = stage
	return ex
}

// WithSearchTypes hands ctx_search the turn's registry snapshot and the
// search.leave_out_never_ranked key, so a full-text search without types
// follows the same rule as REST /api/search and the MCP search tool (#342).
func (ex *Executor) WithSearchTypes(set *blocktype.Set, leaveOutNeverRanked bool) *Executor {
	ex.searchTypes = set
	ex.leaveOutNeverRanked = leaveOutNeverRanked
	return ex
}

// WithSearchWorkMemMax hands ctx_search the bound of search.work_mem_max, as
// REST /api/search and the MCP search tool take it.
func (ex *Executor) WithSearchWorkMemMax(kB *int64) *Executor {
	ex.workMemMaxKB = kB
	return ex
}

// WithFloor hands the executor the floor of the scopes a result's blocks are
// of (issue #750): a tool result's sensitivity, which raises the session's
// level and with it the chat chain of the next model call, is then each
// block's stored level raised to its scope's floor, not the stored level
// alone. The handler resolves it the way the query path resolves a
// candidate's (the caller's floor and the floor of the tenant that owns the
// scope, its rows at every one of its scopes folded in).
func (ex *Executor) WithFloor(f FloorFunc) *Executor {
	ex.floor = f
	return ex
}

// At is a copy of ex for the tool calls of one model call of session, which was
// routed at level. The model wrote their arguments from a conversation of that
// level, so they can carry any of it: a text among them that goes to another
// model (ctx_query's question) goes out at no less, and one that is staged for
// the store (ctx_store, ctx_update) is stored at no less (issue #750). Without
// At the level is empty and counts as credentials, like every level nobody
// declared.
//
// held is the level without what the turn adds for itself: a floor it could not
// read routes its calls at credentials (Engine.historyFloor) and says nothing of
// the conversation, so what is stored in the conversation of a text the model
// wrote counts at held (runStore).
func (ex *Executor) At(level, held backends.Sensitivity, session string) *Executor {
	at := *ex
	at.level, at.held, at.session = level, held, session
	return &at
}

// stageLevel is the StageLevel of a tool call whose arguments name the level
// named; ok is false for a name that is none.
func (ex *Executor) stageLevel(named string) (level StageLevel, ok bool) {
	n := backends.Sensitivity(named)
	return StageLevel{Session: ex.session, Conversation: ex.level, Named: n}, named == "" || backends.ValidSensitivity(n)
}

// badLevelMsg is the refusal of a level the model named that is none.
const badLevelMsg = "sensitivity must be one of credentials, personal, internal, public"

// HasStage reports whether the staging tool is armed (system-prompt gate).
func (ex *Executor) HasStage() bool { return ex.stage != nil }

// Defs returns the tool schemas offered to the model. ctx_store/ctx_update
// appear only on an armed executor — a model must never see a tool that
// cannot run.
func (ex *Executor) Defs() []llm.ToolDef {
	if ex.stage == nil {
		return toolDefs
	}
	defs := make([]llm.ToolDef, 0, len(toolDefs)+2)
	defs = append(defs, toolDefs...)
	return append(defs, storeToolDef, updateToolDef)
}

// Run dispatches one tool call. Unknown tool / bad arguments / not-found /
// ambiguous-prefix / DB error all return OK=false outcomes — only the engine's
// transport/context errors end a turn. scope is the session owner's scope;
// only ctx_query consumes it (QueryRunner) — the other read tools filter on
// readScopes alone.
func (ex *Executor) Run(ctx context.Context, scope string, readScopes []string, apiKeyID string, call llm.ToolCall) ToolOutcome {
	start := time.Now()
	var out ToolOutcome
	switch call.Function.Name {
	case "ctx_query":
		out = ex.runQuery(ctx, scope, readScopes, call.Function.Arguments)
	case "ctx_search":
		out = ex.runSearch(ctx, readScopes, call.Function.Arguments)
	case "ctx_get":
		out = ex.runGet(ctx, readScopes, apiKeyID, call.Function.Arguments)
	case "ctx_recent":
		out = ex.runRecent(ctx, readScopes, call.Function.Arguments)
	case "ctx_store":
		out = ex.runStore(ctx, call.Function.Arguments)
	case "ctx_update":
		out = ex.runUpdate(ctx, call.Function.Arguments)
	default:
		out = errOutcome("unknown tool: " + call.Function.Name)
	}
	out.DurationMs = time.Since(start).Milliseconds()
	out.Chars = len(out.Content)
	return out
}

func (ex *Executor) runQuery(ctx context.Context, scope string, readScopes []string, raw json.RawMessage) ToolOutcome {
	var a struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return errOutcome("invalid arguments: " + err.Error())
	}
	if a.Query == "" {
		return errOutcome("query is required")
	}
	limit := clamp(a.Limit, 5, 1, 10)
	res, err := ex.query.RunQuery(ctx, scope, readScopes, ex.level, a.Query, limit)
	if err != nil {
		return errOutcome("query failed") // laundered — raw error goes to slog upstream
	}
	type qb struct {
		ID              string   `json:"id"`
		Title           string   `json:"title"`
		Category        string   `json:"category"`
		Score           float64  `json:"score"`
		AgeDays         int      `json:"age_days"`
		Content         string   `json:"content,omitempty"`
		Untrusted       bool     `json:"untrusted,omitempty"`
		UntrustedOrigin string   `json:"untrusted_origin,omitempty"`
		RerankRelevance *float64 `json:"rerank_relevance,omitempty"`
	}
	blocks := make([]qb, len(res.Blocks))
	ids := make([]string, len(res.Blocks))
	events := make([]EventBlock, len(res.Blocks))
	for i, b := range res.Blocks {
		// H7: the model-facing row is guarded field by field; the event row
		// below stays verbatim — it is display material for the SPA, not prompt
		// material (design/04 §9-N5 owns the Ops-surface half).
		blocks[i] = qb{
			ID: b.ID, Title: guardText(b.Title), Category: guardText(b.Category),
			Score: b.Score, AgeDays: b.AgeDays, Content: guardText(b.Content),
			Untrusted: b.Untrusted, UntrustedOrigin: b.UntrustedOrigin,
			RerankRelevance: b.RerankRelevance,
		}
		ids[i] = b.ID
		events[i] = EventBlock{ID: b.ID, Title: b.Title, Category: b.Category, Score: b.Score}
	}
	content := mustJSON(map[string]any{"count": len(blocks), "confidence": res.Confidence, "blocks": blocks})
	return ToolOutcome{
		Content:     content,
		Sensitivity: ex.annotate(ctx, ids),
		OK:          true,
		Summary:     fmt.Sprintf("%d blocks", len(blocks)),
		Blocks:      events,
	}
}

func (ex *Executor) runSearch(ctx context.Context, readScopes []string, raw json.RawMessage) ToolOutcome {
	var a struct {
		Query       string   `json:"query"`
		Category    string   `json:"category"`
		RootSession string   `json:"root_session"`
		Tags        []string `json:"tags"`
		Types       []string `json:"types"`
		Limit       int      `json:"limit"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return errOutcome("invalid arguments: " + err.Error())
	}
	if err := store.CheckRootSession(a.RootSession, a.Types); err != nil {
		return errOutcome(err.Error())
	}
	limit := clamp(a.Limit, 10, 1, 20)
	// grantedBlockIDs nil (T40a): the chat-tool read path is NOT live-wired for
	// block grants in T40a (its grant resolution is a later wave) — nil ⇒ no-op.
	// cluster nil (C6): the chat tool has no facet argument — a model that cannot
	// see the graph surfaces has no way to learn a handle, so exposing one here
	// would be a knob nothing can turn.
	// set ex.searchTypes (V-11, issue #295): the turn's registry snapshot marks
	// a row of a type flagged retrieval.untrusted, as on REST /api/search; it
	// also feeds the type exclusion below. An executor without a snapshot
	// (nil) marks nothing — "no statement", never "trusted".
	// types binds like REST's (any name; an unknown one matches nothing), and
	// the exclusion is the rule every search surface shares (#342).
	exclude := store.SearchTypesExclude(ex.searchTypes, ex.leaveOutNeverRanked, a.Query, a.Types, nil)
	var previews []store.BlockPreview
	var err error
	if a.RootSession != "" { // #343: a model reads the id in the text of a checkpoint head or manifest
		previews, _, err = store.SearchBlocksPage(ctx, ex.pool, ex.searchTypes, a.Query, readScopes, a.Category, "", a.RootSession, a.Tags, nil, limit, true, nil, nil, a.Types, exclude, nil, nil)
	} else {
		previews, err = store.SearchBlocks(ctx, ex.pool, ex.searchTypes, a.Query, readScopes, a.Category, a.Tags, limit, true, nil, nil, a.Types, exclude, nil, store.SearchWorkMemMax(ex.workMemMaxKB))
	}
	if err != nil {
		return errOutcome("search failed")
	}
	type sb struct {
		ID              string   `json:"id"`
		Title           string   `json:"title"`
		Category        string   `json:"category"`
		Tags            []string `json:"tags"`
		Preview         string   `json:"preview"`
		UpdatedAt       string   `json:"updated_at"`
		Untrusted       bool     `json:"untrusted,omitempty"`
		UntrustedOrigin string   `json:"untrusted_origin,omitempty"`
	}
	blocks := make([]sb, len(previews))
	ids := make([]string, len(previews))
	events := make([]EventBlock, len(previews))
	for i, p := range previews {
		blocks[i] = sb{ID: p.ID, Title: guardText(p.Title), Category: guardText(p.Category), Tags: guardTexts(p.Tags), Preview: guardText(p.ContentPreview), UpdatedAt: p.UpdatedAt.Format(time.RFC3339), Untrusted: p.Untrusted, UntrustedOrigin: p.UntrustedOrigin} // H7
		ids[i] = p.ID
		events[i] = EventBlock{ID: p.ID, Title: p.Title, Category: p.Category}
	}
	answer := map[string]any{"count": len(blocks), "blocks": blocks}
	// Types were left out: the model learns which, so it can name one in types
	// (#342), also next to hits, which do not show it.
	if leftOut := store.SearchTypesLeftOut(ex.searchTypes, ex.leaveOutNeverRanked, a.Query, a.Types, nil); len(leftOut) > 0 {
		answer["types_left_out"] = leftOut
	}
	return ToolOutcome{
		Content:     mustJSON(answer),
		Sensitivity: ex.annotate(ctx, ids),
		OK:          true,
		Summary:     fmt.Sprintf("%d blocks", len(blocks)),
		Blocks:      events,
	}
}

func (ex *Executor) runGet(ctx context.Context, readScopes []string, apiKeyID string, raw json.RawMessage) ToolOutcome {
	var a struct {
		ID     string `json:"id"`
		Offset int    `json:"offset"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return errOutcome("invalid arguments: " + err.Error())
	}
	if a.ID == "" {
		return errOutcome("id is required")
	}
	// grantedBlockIDs nil (T40a): chat-tool grant resolution is a later wave.
	resolvedID, _, err := store.ResolveBlockID(ctx, ex.pool, a.ID, readScopes, nil)
	if err != nil {
		return errOutcome(err.Error()) // ambiguous prefix / too-short — safe to surface (no URL)
	}
	if resolvedID == "" {
		return errOutcome("block not found")
	}
	block, err := store.GetBlock(ctx, ex.pool, ex.searchTypes, resolvedID, readScopes, nil) // set: the untrusted mark, see runSearch
	if err != nil || block == nil {
		return errOutcome("block not found") // scope-miss laundered to not-found (no oracle)
	}
	// Best-effort access log; a failure must not break the tool.
	_ = store.LogAccess(ctx, ex.pool, apiKeyID, resolvedID, "chat-tool")

	window, truncated, nextOffset := windowContent(block.Content, a.Offset, ex.maxContentWindow)
	// H7 guards the WINDOW, not the content before windowing: next_offset is a
	// rune index into the ORIGINAL content, and inserting CGJ ahead of the cut
	// would shift it and silently break the paging contract.
	result := map[string]any{
		"id":         block.ID,
		"title":      guardText(block.Title),
		"category":   guardText(block.Category),
		"tags":       guardTexts(block.Tags),
		"scope":      block.Scope,
		"created_at": block.CreatedAt.Format(time.RFC3339),
		"updated_at": block.UpdatedAt.Format(time.RFC3339),
		"content":    guardText(window),
	}
	if truncated {
		result["next_offset"] = nextOffset
	}
	// The trust fields as on REST manage get (issue #295), only when set: a
	// map marshals its keys sorted, so a first-party block's result is
	// byte-identical without them.
	if block.Untrusted {
		result["untrusted"] = true
	}
	if block.UntrustedOrigin != "" {
		result["untrusted_origin"] = block.UntrustedOrigin
	}
	return ToolOutcome{
		Content:     mustJSON(result),
		// By the block's own id: resolvedID is a full id as the model wrote
		// it, and in upper case it finds no level and reads as credentials.
		Sensitivity: ex.annotate(ctx, []string{block.ID}),
		OK:          true,
		Truncated:   truncated,
		Summary:     block.Title,
		Blocks:      []EventBlock{{ID: block.ID, Title: block.Title, Category: block.Category}},
	}
}

func (ex *Executor) runRecent(ctx context.Context, readScopes []string, raw json.RawMessage) ToolOutcome {
	var a struct {
		Category string `json:"category"`
		Limit    int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return errOutcome("invalid arguments: " + err.Error())
	}
	previews, err := store.RecentBlocks(ctx, ex.pool, ex.searchTypes, readScopes, a.Category, a.Limit, nil, nil, nil) // set: the untrusted mark, see runSearch; grants nil: chat reads scope-only
	if err != nil {
		return errOutcome("recent failed")
	}
	type rb struct {
		ID              string `json:"id"`
		Title           string `json:"title"`
		Category        string `json:"category"`
		Preview         string `json:"preview"`
		UpdatedAt       string `json:"updated_at"`
		Untrusted       bool   `json:"untrusted,omitempty"`
		UntrustedOrigin string `json:"untrusted_origin,omitempty"`
	}
	blocks := make([]rb, len(previews))
	ids := make([]string, len(previews))
	events := make([]EventBlock, len(previews))
	for i, p := range previews {
		blocks[i] = rb{ID: p.ID, Title: guardText(p.Title), Category: guardText(p.Category), Preview: guardText(p.ContentPreview), UpdatedAt: p.UpdatedAt.Format(time.RFC3339), Untrusted: p.Untrusted, UntrustedOrigin: p.UntrustedOrigin} // H7
		ids[i] = p.ID
		events[i] = EventBlock{ID: p.ID, Title: p.Title, Category: p.Category}
	}
	content := mustJSON(map[string]any{"count": len(blocks), "blocks": blocks})
	return ToolOutcome{
		Content:     content,
		Sensitivity: ex.annotate(ctx, ids),
		OK:          true,
		Summary:     fmt.Sprintf("%d blocks", len(blocks)),
		Blocks:      events,
	}
}

// annotate folds max(sensitivity) over the blocks a result carries, each
// raised to its scope's floor (ex.floor, issue #750). No blocks (empty
// result, error) → public (nothing to protect). A block whose row went
// missing between retrieval and lookup → credentials, fail-closed (a real
// block we could not classify, §2.3a); a lookup error, or a floor that cannot
// be read → credentials for the whole set.
func (ex *Executor) annotate(ctx context.Context, ids []string) backends.Sensitivity {
	if len(ids) == 0 {
		return backends.SensPublic
	}
	m, err := store.FetchSensitivities(ctx, ex.pool, ids)
	if err != nil {
		return backends.SensCredentials
	}
	apply := func(s backends.Sensitivity, _ string) backends.Sensitivity { return s }
	if ex.floor != nil {
		scopes := make([]string, 0, 2)
		for _, bs := range m {
			if !slices.Contains(scopes, bs.Scope) {
				scopes = append(scopes, bs.Scope)
			}
		}
		f, err := ex.floor(ctx, scopes)
		if err != nil {
			return backends.SensCredentials
		}
		apply = f
	}
	senses := make([]backends.Sensitivity, 0, len(ids))
	for _, id := range ids {
		if bs, ok := m[id]; ok {
			senses = append(senses, apply(bs.Sensitivity, bs.Scope))
		} else {
			senses = append(senses, backends.SensCredentials)
		}
	}
	return backends.MaxSensitivity(senses...)
}

// floored is s raised to scope's floor (ex.floor, issue #750): the level of a
// staged update's card, which carries the target block's title, category and
// scope. Credentials when the floor cannot be read; s as it is on an executor
// without a floor.
func (ex *Executor) floored(ctx context.Context, s backends.Sensitivity, scope string) backends.Sensitivity {
	if ex.floor == nil {
		return s
	}
	f, err := ex.floor(ctx, []string{scope})
	if err != nil {
		return backends.SensCredentials
	}
	return f(s, scope)
}

// windowContent returns the rune-safe content window starting at offset, the
// truncation flag and the next offset to page from (0 when complete).
func windowContent(content string, offset, maxChars int) (window string, truncated bool, nextOffset int) {
	if offset < 0 {
		offset = 0
	}
	runes := []rune(content)
	if offset >= len(runes) {
		return "", false, 0
	}
	end := offset + maxChars
	if end >= len(runes) {
		return string(runes[offset:]), false, 0
	}
	return string(runes[offset:end]) + fmt.Sprintf("\n…[truncated, continue with offset=%d]", end), true, end
}

func errOutcome(msg string) ToolOutcome {
	return ToolOutcome{
		Content:     mustJSON(map[string]string{"error": msg}),
		Sensitivity: backends.SensPublic,
		OK:          false,
		Summary:     msg,
	}
}

func clamp(v, def, lo, hi int) int {
	if v <= 0 {
		return def
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		// The inputs are all string/number/[]string maps — Marshal cannot fail;
		// fall back to a valid error object rather than emitting broken JSON.
		return `{"error":"failed to encode tool result"}`
	}
	return string(b)
}

// toolDefs are the four read-only tools offered to the chat model (design §3.7).
// Descriptions push full UUIDs (ctx_get prefix resolution is a full-scan at 1M
// blocks, R12) and the offset paging for large blocks.
var toolDefs = []llm.ToolDef{
	{Type: "function", Function: llm.ToolDefFunction{
		Name:        "ctx_query",
		Description: "Hybrid semantic+fulltext retrieval over the knowledge store. Returns the top blocks with content snippets, ranked. Use for any content question. Query may be in any language.",
		Parameters: json.RawMessage(`{"type":"object","properties":{` +
			`"query":{"type":"string","description":"natural-language question"},` +
			`"limit":{"type":"integer","minimum":1,"maximum":10,"default":5}},` +
			`"required":["query"]}`),
	}},
	{Type: "function", Function: llm.ToolDefFunction{
		Name:        "ctx_search",
		Description: "Lightweight listing/browse of blocks by keywords, category and/or tags. Returns titles and 200-char previews — use ctx_get for full content.",
		Parameters: json.RawMessage(`{"type":"object","properties":{` +
			`"query":{"type":"string"},` +
			`"category":{"type":"string"},` +
			`"tags":{"type":"array","items":{"type":"string"}},` +
			`"types":{"type":"array","items":{"type":"string"},"description":"restrict to these block types; name checkpoint or system-meta to search them by keywords. An empty answer lists the types it did not search in types_left_out"},` +
			`"root_session":{"type":"string","description":"only the checkpoint blocks of one saved conversation, by the root session id its checkpoint head and manifests state; needs types [\"checkpoint\"]"},` +
			`"limit":{"type":"integer","minimum":1,"maximum":20,"default":10}}}`),
	}},
	{Type: "function", Function: llm.ToolDefFunction{
		Name:        "ctx_get",
		Description: "Fetch one block's full content. Pass the full 36-char UUID (ids arrive complete in ctx_query/ctx_search results); unique prefixes of >=8 chars work but are slower. For content beyond the returned window, call again with the offset given in the truncation marker.",
		Parameters: json.RawMessage(`{"type":"object","properties":{` +
			`"id":{"type":"string"},` +
			`"offset":{"type":"integer","minimum":0,"default":0}},` +
			`"required":["id"]}`),
	}},
	{Type: "function", Function: llm.ToolDefFunction{
		Name:        "ctx_recent",
		Description: "List recently created or updated blocks (titles + previews), newest first. Use for temporal questions like 'what did I save this week'. Optional category filter.",
		Parameters: json.RawMessage(`{"type":"object","properties":{` +
			`"category":{"type":"string"},` +
			`"limit":{"type":"integer","minimum":1,"maximum":50,"default":10}}}`),
	}},
}

// sensitivityParam is the level a staged write may name (StageLevel.Named).
const sensitivityParam = `"sensitivity":{"type":"string","enum":["credentials","personal","internal","public"],"description":"only when the user asks for a stricter level than the conversation has; a lower one has no effect"}`

// storeToolDef is the ctx_store schema — offered ONLY by an armed executor
// (Defs). No scope parameter on purpose: the scope is the caller key's
// home_scope. The sensitivity resolves from the settings default, the
// credentials detector and the conversation (StageLevel); the model can name a
// higher level and never a lower one.
var storeToolDef = llm.ToolDef{Type: "function", Function: llm.ToolDefFunction{
	Name:        "ctx_store",
	Description: "Save a NEW knowledge block. The write is NOT executed immediately: it is STAGED and the user must approve it via a confirmation card shown in the UI. After staging, tell the user to confirm or dismiss the card — never call ctx_store again for the same content.",
	Parameters: json.RawMessage(`{"type":"object","properties":{` +
		`"category":{"type":"string","description":"knowledge category, e.g. infrastructure, decisions, projects, reference, learnings"},` +
		`"title":{"type":"string","description":"precise block title (category+title upserts)"},` +
		`"content":{"type":"string","description":"the block content (markdown)"},` +
		`"tags":{"type":"array","items":{"type":"string"}},` +
		`"metadata":{"type":"object"},` + sensitivityParam + `},` +
		`"required":["category","title","content"]}`),
}}

// updateToolDef is the ctx_update schema (D-W6c) — offered ONLY by an armed
// executor (Defs), staged like ctx_store (default-confirm by birth). Field
// semantics mirror the MCP update tool: omit = unchanged, [] / {} = clear.
// No scope/type parameters — an update never moves a block's scope and the
// model steers no type. A sensitivity it names only raises (StageLevel).
var updateToolDef = llm.ToolDef{Type: "function", Function: llm.ToolDefFunction{
	Name:        "ctx_update",
	Description: "Update an EXISTING knowledge block (partial: only the fields you pass change; [] clears tags, {} clears metadata). The update is NOT executed immediately: it is STAGED and the user must approve a confirmation card in the UI. If the block changes before the user confirms, the confirmation is rejected and you must re-stage. Never call ctx_update twice for the same change.",
	Parameters: json.RawMessage(`{"type":"object","properties":{` +
		`"id":{"type":"string","description":"the block's UUID (from ctx_query/ctx_search/ctx_get results)"},` +
		`"category":{"type":"string","description":"new category (omit = unchanged)"},` +
		`"title":{"type":"string","description":"new title (omit = unchanged)"},` +
		`"content":{"type":"string","description":"new content (omit = unchanged)"},` +
		`"tags":{"type":"array","items":{"type":"string"},"description":"replacement tag set ([] clears, omit = unchanged)"},` +
		`"metadata":{"type":"object","description":"replacement metadata ({} clears, omit = unchanged)"},` + sensitivityParam + `},` +
		`"required":["id"]}`),
}}

// runStore stages a chat write (D-W6b) — it NEVER executes one. The stage
// runner runs every direct-path write gate first; a gate rejection comes back
// as a normal OK=false tool outcome (the model self-corrects, §3.7). On
// success the outcome content tells the model the write awaits the USER's
// confirmation, and Staged carries the card payload for the UI. The outcome
// is as sensitive as the text the model wrote, which the assistant message
// before it holds already, and what the card adds (TargetSensitivity). The
// text counts at the level the conversation holds (At): a turn that ran at
// credentials because a floor could not be read stages at credentials, and does
// not leave the conversation there for good. The level the block will have is not its measure: the
// default for new blocks says nothing about this text, and would raise the
// conversation, and with it every later write of it, to that default (issue
// #750).
func (ex *Executor) runStore(ctx context.Context, raw json.RawMessage) ToolOutcome {
	if ex.stage == nil {
		return errOutcome("ctx_store is not available")
	}
	var a struct {
		Category string         `json:"category"`
		Title    string         `json:"title"`
		Content  string         `json:"content"`
		Tags     []string       `json:"tags"`
		Metadata map[string]any `json:"metadata"`
		Level    string         `json:"sensitivity"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return errOutcome("ctx_store: invalid arguments")
	}
	level, ok := ex.stageLevel(a.Level)
	if !ok {
		return errOutcome("ctx_store: " + badLevelMsg)
	}
	staged, reject, err := ex.stage.StageWrite(ctx, level, a.Category, a.Title, a.Content, a.Tags, a.Metadata)
	if err != nil {
		return level.counted(errOutcome("ctx_store: staging failed"))
	}
	if reject != "" {
		return level.counted(errOutcome("ctx_store rejected: " + reject))
	}
	return level.counted(ToolOutcome{
		Content: mustJSON(map[string]any{
			"staged": staged,
			"note":   "Write staged, NOT saved yet. The user must confirm the card shown in the UI. Tell the user to confirm or dismiss it; do not call ctx_store again for this content.",
		}),
		Sensitivity: backends.MaxSensitivity(ex.held, backends.Sensitivity(staged.TargetSensitivity)),
		OK:          true,
		Summary:     "staged — awaiting user confirmation",
		Staged:      staged,
	})
}

// runUpdate stages a chat block update (D-W6c) — like runStore it NEVER
// executes one. Field pointers keep the omit-vs-clear distinction the staged
// form hash-binds (update_fields list); the TOCTOU pin is captured by the
// stage runner. The outcome sensitivity is the TARGET block's (fail-closed on
// an unknown one), raised to its scope's floor (issue #750): the staged card
// carries the target's category, title and scope for every field the update
// leaves alone, and the engine writes this content with this sensitivity
// into history and the turn maximum (§9h). A higher level the model named
// counts (StageLevel.counted).
func (ex *Executor) runUpdate(ctx context.Context, raw json.RawMessage) ToolOutcome {
	if ex.stage == nil {
		return errOutcome("ctx_update is not available")
	}
	var a struct {
		ID       string         `json:"id"`
		Category *string        `json:"category"`
		Title    *string        `json:"title"`
		Content  *string        `json:"content"`
		Tags     []string       `json:"tags"`
		Metadata map[string]any `json:"metadata"`
		Level    string         `json:"sensitivity"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return errOutcome("ctx_update: invalid arguments")
	}
	level, ok := ex.stageLevel(a.Level)
	if !ok {
		return errOutcome("ctx_update: " + badLevelMsg)
	}
	if a.ID == "" {
		return level.counted(errOutcome("ctx_update: id is required"))
	}
	staged, reject, err := ex.stage.StageUpdate(ctx, level, a.ID, a.Category, a.Title, a.Content, a.Tags, a.Metadata)
	if err != nil {
		return level.counted(errOutcome("ctx_update: staging failed"))
	}
	if reject != "" {
		return level.counted(errOutcome("ctx_update rejected: " + reject))
	}
	return level.counted(ToolOutcome{
		Content: mustJSON(map[string]any{
			"staged": staged,
			"note":   "Update staged, NOT applied yet. The user must confirm the card shown in the UI. Tell the user to confirm or dismiss it; do not call ctx_update again for this change.",
		}),
		Sensitivity: ex.floored(ctx, backends.MaxSensitivity(backends.SensPublic, backends.Sensitivity(staged.TargetSensitivity)), staged.Scope),
		OK:          true,
		Summary:     "staged update — awaiting user confirmation",
		Staged:      staged,
	})
}
