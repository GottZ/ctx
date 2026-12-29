package chat

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/store"
)

// The call archive of the web chat (#680 layer 2): every stream run of a turn
// is a call of the pipeline web-chat. Its row names
//
//   - the session owner's scope as its home scope, and the tenant that scope
//     belonged to when the turn began (read with the per-turn suspend cut,
//     before the turn reads its history): the user's messages and the
//     model's answers are the session's;
//   - every block whose text or title a tool result of the session shows,
//     in the history the turn read (all of it, also the messages the budget
//     leaves out: an answer the prompt keeps can quote a tool result it
//     dropped) and in the turn's own tool results, with the scope each block
//     has: a hard delete of one of them takes the row;
//   - the sensitivity the turn's chain resolved at (the request's and the
//     session's high-water mark, which every tool result raised);
//   - the builder's inputs (chatInputs): what renders the messages of the
//     call again (renderMessages).
//
// A tool result whose blocks cannot be read from it, a block whose scope
// cannot be read (it is gone, or the read failed) and an owner scope
// without a tenant give the call no row: the row would name fewer blocks or
// scopes than its prompt shows, or no tenant would answer for it.

// turnArchiveKey carries a turn's turnArchive to its stream runs.
type turnArchiveKey struct{}

// turnArchive is what one turn hands the call archive for each of its stream
// calls. A turn is sequential: its runs read and fill the memos one after
// another.
type turnArchive struct {
	pool     *pgxpool.Pool
	owner    callarchive.Owner
	apiKeyID string
	// history is every stored message the turn read; base holds the
	// builder's inputs of the system prompt and the history window (its
	// kept messages are history[base.Dropped:], filled in for a recorded
	// call), and histWire the number of messages that window put on the
	// wire (the turn's own messages follow them).
	history  []store.ChatMessage
	base     chatInputs
	histWire int

	// group is the session's id: the calls of one conversation share it
	// (callarchive.Call.Group).
	group      string
	histBlocks []string
	histKnown  bool // histBlocks is read
	histOK     bool // every tool result of the history named its blocks
	scopes     map[string]string
}

// withTurnArchive returns ctx carrying ta for the turn's stream runs.
func withTurnArchive(ctx context.Context, ta *turnArchive) context.Context {
	return context.WithValue(ctx, turnArchiveKey{}, ta)
}

func turnArchiveFrom(ctx context.Context) *turnArchive {
	ta, _ := ctx.Value(turnArchiveKey{}).(*turnArchive)
	return ta
}

// chatInputs are the web chat's builder inputs: the system prompt's clock,
// zone and tool access, and the history window over the session's stored
// messages — the messages it kept, as they are stored, whether it cut the
// older tool results, and how many older ones it left out — then the
// messages the turn appended (the model's tool calls, the tool results, the
// closing call's prompt). renderMessages renders the messages of the call
// from them. Zone names the zone where Timezone is "Local", which the prompt
// shows as it is and another host reads as its own (callarchive.ZoneName).
type chatInputs struct {
	Clock              time.Time  `json:"clock"`
	Timezone           string     `json:"timezone"`
	Zone               string     `json:"zone,omitempty"`
	ToolsStaged        bool       `json:"tools_staged"`
	HistoryBudgetChars int        `json:"history_budget_chars"`
	Condensed          bool       `json:"condensed"`
	Dropped            int        `json:"dropped"`
	History            []inputMsg `json:"history"`
	Turn               []inputMsg `json:"turn"`
	// WindowBudget is the rune budget fitWindow cut the messages of the call
	// to, where the window of the row did not hold them (#745); absent where
	// it did, and the call sent them whole.
	WindowBudget int `json:"window_budget,omitempty"`
}

// inputMsg is one message of the inputs: a stored one (tool_calls as
// stored) or one the turn holds in memory (tool_calls as the wire writes
// them, and the anthropic answer's blocks it replays).
type inputMsg struct {
	Role           string            `json:"role"`
	Content        string            `json:"content"`
	ToolCalls      json.RawMessage   `json:"tool_calls,omitempty"`
	ToolCallID     string            `json:"tool_call_id,omitempty"`
	ProviderBlocks []json.RawMessage `json:"provider_blocks,omitempty"`
}

func storedInput(m store.ChatMessage) inputMsg {
	return inputMsg{Role: m.Role, Content: m.Content, ToolCalls: m.ToolCalls, ToolCallID: m.ToolCallID}
}

func (m inputMsg) stored() store.ChatMessage {
	return store.ChatMessage{Role: m.Role, Content: m.Content, ToolCalls: m.ToolCalls, ToolCallID: m.ToolCallID}
}

func turnInput(m llm.ChatMsg) inputMsg {
	in := inputMsg{Role: m.Role, Content: m.Content, ToolCallID: m.ToolCallID, ProviderBlocks: m.ProviderBlocks}
	if len(m.ToolCalls) > 0 {
		in.ToolCalls = marshalToolCalls(m.ToolCalls)
	}
	return in
}

// renderMessages renders the messages of a web chat call from its inputs:
// the system prompt, the history window and the turn's messages, as the
// harness put them on the wire.
func renderMessages(in chatInputs) []llm.ChatMsg {
	out := []llm.ChatMsg{{Role: "system", Content: systemPromptFor(in.Clock, in.Timezone, in.ToolsStaged)}}
	kept := make([]store.ChatMessage, len(in.History))
	for i, m := range in.History {
		kept[i] = m.stored()
	}
	out = append(out, renderHistory(kept, in.Condensed)...)
	for _, m := range in.Turn {
		w := toWire(m.stored())
		w.ProviderBlocks = m.ProviderBlocks
		out = append(out, w)
	}
	if in.WindowBudget > 0 {
		out, _ = fitWindow(out, len(in.History), in.WindowBudget)
	}
	return out
}

// streamCall is the call archive's view of one runStream: its messages, and
// what every run of it shares (base), read once, at the first run while the
// archive records.
type streamCall struct {
	ta       *turnArchive
	msgs     []llm.ChatMsg
	required backends.Sensitivity
	read     bool
	base     *callBase
}

// callBase is what the calls of one runStream share. in are the inputs
// before they are marshalled, for a run whose row got the messages cut.
type callBase struct {
	in       chatInputs
	inputs   json.RawMessage
	blockIDs []string
	scopes   []string
}

// forStream is the archive's view of one runStream of the turn; without a
// turn (a stream run outside RunTurn) its calls are none.
func (ta *turnArchive) forStream(msgs []llm.ChatMsg, required backends.Sensitivity) streamCall {
	return streamCall{ta: ta, msgs: msgs, required: required}
}

// call is the call context of one run while the archive records: a fresh
// call id in the session's group, the run's inputs, blocks and scopes. nil
// when ready read nothing (the archive did not admit the call, or the call
// cannot name every block and scope its prompt shows) or recording is off
// by now. It reads nothing itself: never under the run's lease.
//
// rep is the verdict of the run's window pass (fitRow): a run whose messages
// it cut names the budget in its inputs, so they render the call again.
func (sc *streamCall) call(rep promptguard.Report) *callarchive.Call {
	if sc.base == nil || !callarchive.Enabled() {
		return nil
	}
	c := callarchive.NewCall("web-chat")
	c.Group = sc.ta.group
	c.Inputs = sc.base.inputs
	if rep.Cut() {
		in := sc.base.in
		in.WindowBudget = rep.Budget
		c.Inputs = callarchive.MarshalInputs(in)
	}
	c.BlockIDs = sc.base.blockIDs
	c.Scopes = sc.base.scopes
	c.Sensitivity = string(sc.required)
	c.Caller = sc.ta.apiKeyID
	c.HomeScope, c.HomeTenant = sc.ta.owner.HomeScope, sc.ta.owner.Tenant
	return c
}

// ready reads what the runs share, once, while the archive admits a web
// chat call for the owner's tenant at the turn's sensitivity
// (callarchive.Admits): a call of a tenant that does not record, or one
// above archive.max_sensitivity, reads nothing for the archive. The harness
// calls it before the runStream's first lease, so the read (one indexed
// query at most) holds no lease; a runStream that began before the archive
// admitted its calls writes no row (its next one does).
func (sc *streamCall) ready(ctx context.Context) {
	if sc.ta == nil || sc.read {
		return
	}
	sc.read = true
	if !callarchive.Admits("web-chat", sc.ta.owner.Tenant, string(sc.required)) {
		return
	}
	sc.base = sc.ta.prepare(ctx, sc.msgs)
}

// archiveCall is the context of one run of a stream call: runCtx with the
// run's call context while the archive records (sc.call) and its attempt on
// row b at index i of the walk (llm.StreamAttempt), and the call's id for the
// llmlog row's metadata.call_id ("" for none).
func archiveCall(runCtx context.Context, sc *streamCall, b backends.Backend, i int, model string, opts llm.Options, rep promptguard.Report) (context.Context, string) {
	c := sc.call(rep)
	if c == nil {
		return runCtx, ""
	}
	return llm.StreamAttempt(callarchive.WithCall(runCtx, c), b, i, model, opts), c.ID
}

// blockScopeTimeout bounds the read of the scopes of a call's blocks: a slow
// read costs the call at most this, and then only its archive row.
const blockScopeTimeout = 2 * time.Second

// prepare reads what the runs of one runStream share: the blocks every tool
// result of the session and the turn shows, their scopes, and the inputs.
// nil when a tool result does not name its blocks or a block's scope cannot
// be read.
func (ta *turnArchive) prepare(ctx context.Context, msgs []llm.ChatMsg) *callBase {
	if !ta.histKnown {
		ta.histKnown = true
		ta.histBlocks, ta.histOK = storedToolBlocks(ta.history)
	}
	if !ta.histOK {
		return nil
	}
	turn := msgs[min(1+ta.histWire, len(msgs)):]
	ids := append([]string(nil), ta.histBlocks...)
	for _, m := range turn {
		if m.Role != "tool" {
			continue
		}
		got, ok := toolResultBlocks(m.Content)
		if !ok {
			return nil
		}
		ids = append(ids, got...)
	}
	ids = callarchive.SortedSet(ids...)
	scopes, ok := ta.blockScopes(ctx, ids)
	if !ok {
		return nil
	}
	in := ta.base
	if z := callarchive.ZoneName(in.Timezone); z != in.Timezone {
		in.Zone = z
	}
	in.History = make([]inputMsg, 0, len(ta.history)-in.Dropped)
	for _, m := range ta.history[in.Dropped:] {
		in.History = append(in.History, storedInput(m))
	}
	in.Turn = make([]inputMsg, len(turn))
	for i, m := range turn {
		in.Turn[i] = turnInput(m)
	}
	return &callBase{
		in:       in,
		inputs:   callarchive.MarshalInputs(in),
		blockIDs: ids,
		scopes:   callarchive.SortedSet(append(scopes, ta.owner.HomeScope)...),
	}
}

// blockScopes are the scopes of ids, read for the ids the turn has not read
// yet; false when one is gone or the read failed.
func (ta *turnArchive) blockScopes(ctx context.Context, ids []string) ([]string, bool) {
	if ta.scopes == nil {
		ta.scopes = map[string]string{}
	}
	var missing []string
	for _, id := range ids {
		if _, ok := ta.scopes[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 && ta.pool != nil {
		rctx, cancel := context.WithTimeout(ctx, blockScopeTimeout)
		got, err := store.BlockScopes(rctx, ta.pool, missing)
		cancel()
		if err != nil {
			// A turn the client ended needs no word: its call does not run.
			if ctx.Err() == nil {
				slog.Warn("chat: the scopes of the blocks a web chat call shows could not be read; the call writes no archive row",
					"error", err)
			}
			return nil, false
		}
		for id, s := range got {
			ta.scopes[id] = s
		}
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		s, ok := ta.scopes[id]
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// storedToolBlocks are the blocks the tool results among msgs show; false
// when one of them does not say which.
func storedToolBlocks(msgs []store.ChatMessage) ([]string, bool) {
	var ids []string
	for _, m := range msgs {
		if m.Role != "tool" {
			continue
		}
		got, ok := toolResultBlocks(m.Content)
		if !ok {
			return nil, false
		}
		ids = append(ids, got...)
	}
	return ids, true
}

// toolResultBlocks are the ids of the blocks a tool result shows, read from
// the result as the executor writes it: the rows of ctx_query, ctx_search
// and ctx_recent ("blocks", each with its "id"), the block of ctx_get
// ("id"), the target of a staged ctx_update ("staged"."target_id"; a staged
// ctx_store shows the model's own text and no block), and none for an error
// ("error"). Any other form, and an id that is no uuid, is false: the
// result's blocks are not known. The ids come back in the database's text
// form, the key of every map of block scopes: the target of a staged update
// is a full id as the model wrote it (store.ResolveBlockID returns one
// verbatim), upper case included.
func toolResultBlocks(content string) ([]string, bool) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &top); err != nil {
		return nil, false
	}
	var ids []string
	known := false
	if raw, ok := top["blocks"]; ok {
		var rows []struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &rows); err != nil {
			return nil, false
		}
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		known = true
	}
	if raw, ok := top["id"]; ok {
		var id string
		if err := json.Unmarshal(raw, &id); err != nil {
			return nil, false
		}
		ids = append(ids, id)
		known = true
	}
	if raw, ok := top["staged"]; ok {
		var st struct {
			TargetID string `json:"target_id"`
		}
		if err := json.Unmarshal(raw, &st); err != nil {
			return nil, false
		}
		if st.TargetID != "" {
			ids = append(ids, st.TargetID)
		}
		known = true
	}
	if _, ok := top["error"]; ok {
		known = true
	}
	if !known {
		return nil, false
	}
	for i, id := range ids {
		u, err := uuid.Parse(id)
		if err != nil {
			return nil, false
		}
		ids[i] = u.String()
	}
	return ids, true
}
