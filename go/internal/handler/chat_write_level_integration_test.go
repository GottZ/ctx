//go:build integration

// Issue #750, the last of its points: what the model stages in the web chat
// (ctx_store, ctx_update) is stored at no less than the level of the
// conversation it was written from. Through the production routes: a scripted
// model behind POST /api/chat/stream calls the tools, POST /api/confirm
// executes the card, and the stored row is read back.
//
// RED on origin/root ed637295: a new block of a conversation that read a
// credentials block is stored at internal, the default there, and an updated or
// overwritten one keeps the level it had. An update's card names no level, the
// confirm answers none (the cases whose level is the same fail on that alone),
// and a staged store raises its conversation to the default of new blocks.
// TestWritesOutsideTheWebChatKeepTheirLevels passes there as here.
//
//	go test -tags=integration ./internal/handler/ -run 'TestWebChatWrite|TestWritesOutsideTheWebChat' -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/chat"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// cwlCall is one tool call of the scripted model.
type cwlCall struct {
	name string
	args map[string]any
}

// cwlModel answers the model calls of a chat in order: each step is the tool
// calls of one answer, and past the last step it says "done".
func cwlModel(t *testing.T, steps ...[]cwlCall) *chatLLM {
	t.Helper()
	var mu sync.Mutex
	next := 0
	frame := func(j string) string { return "data: " + j + "\n\n" }
	c := &chatLLM{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		i := next
		next++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if i >= len(steps) {
			_, _ = fmt.Fprint(w, frame(`{"choices":[{"index":0,"delta":{"content":"done"},"finish_reason":null}]}`)+
				frame(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)+"data: [DONE]\n\n")
			return
		}
		calls := make([]map[string]any, len(steps[i]))
		for n, s := range steps[i] {
			args, _ := json.Marshal(s.args)
			calls[n] = map[string]any{"index": n, "id": fmt.Sprintf("c%d-%d", i, n), "type": "function",
				"function": map[string]any{"name": s.name, "arguments": string(args)}}
		}
		delta, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": calls}}}})
		_, _ = fmt.Fprint(w, frame(string(delta))+
			frame(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)+"data: [DONE]\n\n")
	}))
	t.Cleanup(c.srv.Close)
	return c
}

// cwlFixture is the fixture of TestTenantFloorHoldsForEveryKey with a key that
// chats in tfr:a, where defBlock is the default level of new blocks.
type cwlFixture struct {
	*tfrFixture
	key  *auth.AuthResult
	cs   *config.Store
	seen int // blocks and titles made so far
}

func newCWL(t *testing.T, defBlock backends.Sensitivity) *cwlFixture {
	t.Helper()
	f := &cwlFixture{tfrFixture: tfrSetup(t)}
	f.key = f.tfrFixture.key(t, "cwl-chat", tfrFirst, nil, f.tenant, auth.RoleMember)
	f.at(defBlock)
	return f
}

// at sets the default level of new blocks.
func (f *cwlFixture) at(defBlock backends.Sensitivity) {
	base := bw2Config()
	base.WebChat = config.Defaults().WebChat
	base.Writes = config.Defaults().Writes
	base.Pool.DefaultQuerySensitivity = backends.SensPublic
	base.Pool.DefaultBlockSensitivity = defBlock
	f.cs = config.NewStore(base)
	f.cs.SetOverlay(settings.TenantOverlay(f.pool))
}

// title is a title no other block has.
func (f *cwlFixture) title(what string) string {
	f.seen++
	return fmt.Sprintf("cwl %s %d", what, f.seen)
}

// put writes a block of tfr:a at level by hand and returns its id and title.
func (f *cwlFixture) put(t *testing.T, level backends.Sensitivity) (id, title string) {
	t.Helper()
	title = f.title("block")
	b, err := store.UpsertBlock(context.Background(), f.pool, "cwl", title, "body of "+title, []string{"old"}, nil, tfrFirst, true,
		store.SensitivityWrite{Value: level, Manual: true}, "")
	if err != nil {
		t.Fatalf("write %q: %v", title, err)
	}
	return b.ID, title
}

// turn runs one turn of the session sid ("" for a new one) at public over a
// scripted model and returns the session's id and the turn's cards.
func (f *cwlFixture) turn(t *testing.T, sid string, steps ...[]cwlCall) (session string, cards []map[string]any) {
	t.Helper()
	h := wcsHandler(t, f.tfrFixture, f.cs, wcsRow("f", cwlModel(t, steps...), backends.TrustFull, 1))
	body := wcsTurn(t, h, f.key, sid)
	sess := wcsEvents(t, body, "session")
	if len(sess) != 1 || len(wcsEvents(t, body, "done")) != 1 {
		t.Fatalf("premise: the turn did not end:\n%s", body)
	}
	for _, r := range wcsEvents(t, body, "tool_result") {
		if card, ok := r["staged"].(map[string]any); ok {
			cards = append(cards, card)
		}
	}
	return sess[0]["session_id"].(string), cards
}

// confirm executes a card through POST /api/confirm and returns the block it
// answers.
func (f *cwlFixture) confirm(t *testing.T, card map[string]any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"payload_hash": card["payload_hash"]})
	req := httptest.NewRequest(http.MethodPost, "/api/confirm", strings.NewReader(string(raw))).
		WithContext(context.WithValue(context.Background(), authResultKey, f.key))
	w := httptest.NewRecorder()
	NewConfirmHandler(f.pool, f.reg).HandleConfirm(w, req)
	var got struct {
		Block map[string]any `json:"block"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); w.Code != http.StatusOK || err != nil {
		t.Fatalf("confirm: %d %s", w.Code, w.Body.String())
	}
	return got.Block
}

// stored is a block's level and its source.
func (f *cwlFixture) stored(t *testing.T, id string) (level, source string) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(),
		`SELECT sensitivity, sensitivity_source FROM context_blocks WHERE id = $1::uuid`, id).Scan(&level, &source); err != nil {
		t.Fatalf("read %s: %v", id, err)
	}
	return level, source
}

// want checks a card, the answer of its confirm and the stored block: level
// and source of the row, and the level the write has by itself, which the card
// names only where the conversation raised it (without).
func (f *cwlFixture) want(t *testing.T, card map[string]any, level backends.Sensitivity, source string, without backends.Sensitivity) {
	t.Helper()
	if card["sensitivity"] != string(level) {
		t.Errorf("the card says %v, want %s", card["sensitivity"], level)
	}
	if got, _ := card["sensitivity_without"].(string); got != string(without) {
		t.Errorf("the card names %q as the level without the conversation, want %q", got, without)
	}
	b := f.confirm(t, card)
	if b["sensitivity"] != string(level) {
		t.Errorf("the confirm answers %v, want %s", b["sensitivity"], level)
	}
	if l, s := f.stored(t, b["id"].(string)); l != string(level) || s != source {
		t.Errorf("the block is stored at %s by %s, want %s by %s", l, s, level, source)
	}
}

func cwlGet(id string) []cwlCall { return []cwlCall{{"ctx_get", map[string]any{"id": id}}} }

func cwlStore(title string, more map[string]any) []cwlCall {
	args := map[string]any{"category": "cwl", "title": title, "content": "what the block said, in other words"}
	for k, v := range more {
		args[k] = v
	}
	return []cwlCall{{"ctx_store", args}}
}

func cwlUpdate(id string, args map[string]any) []cwlCall {
	args["id"] = id
	return []cwlCall{{"ctx_update", args}}
}

func TestWebChatWritesTakeTheLevelOfTheirConversation(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	const (
		public, internal      = backends.SensPublic, backends.SensInternal
		personal, credentials = backends.SensPersonal, backends.SensCredentials
	)
	f := newCWL(t, internal)
	secret, _ := f.put(t, credentials)
	private, _ := f.put(t, personal)

	// one is the only card of a turn of a new conversation.
	one := func(t *testing.T, steps ...[]cwlCall) map[string]any {
		t.Helper()
		_, cards := f.turn(t, "", steps...)
		if len(cards) != 1 {
			t.Fatalf("premise: %d cards, want 1", len(cards))
		}
		return cards[0]
	}

	t.Run("a_new_block", func(t *testing.T) {
		f.want(t, one(t, cwlGet(secret), cwlStore(f.title("new"), nil)), credentials, "derived", internal)
	})
	t.Run("a_new_block_of_a_conversation_below_the_default", func(t *testing.T) {
		f.want(t, one(t, cwlStore(f.title("new"), nil)), internal, "default", "")
	})
	t.Run("a_new_block_of_a_conversation_at_the_default", func(t *testing.T) {
		// Same level, but not one the LLM audit may take back.
		f.at(credentials)
		defer f.at(internal)
		f.want(t, one(t, cwlGet(secret), cwlStore(f.title("new"), nil)), credentials, "derived", "")
	})
	t.Run("a_store_over_a_block", func(t *testing.T) {
		_, low := f.put(t, public)
		f.want(t, one(t, cwlGet(private), cwlStore(low, nil)), personal, "derived", public)
		_, high := f.put(t, credentials)
		f.want(t, one(t, cwlGet(private), cwlStore(high, nil)), credentials, "manual", "")
		_, same := f.put(t, public)
		f.want(t, one(t, cwlStore(same, nil)), public, "manual", "")
	})
	t.Run("an_update", func(t *testing.T) {
		for name, change := range map[string]map[string]any{
			"content":  {"content": "new text"},
			"tags":     {"tags": []string{"new"}},
			"title":    {"title": f.title("renamed")},
			"metadata": {"metadata": map[string]any{"note": "new"}},
		} {
			t.Run(name, func(t *testing.T) {
				id, _ := f.put(t, internal)
				f.want(t, one(t, cwlGet(secret), cwlUpdate(id, change)), credentials, "derived", internal)
			})
		}
	})
	t.Run("an_update_never_lowers", func(t *testing.T) {
		id, _ := f.put(t, credentials)
		f.want(t, one(t, cwlGet(private), cwlUpdate(id, map[string]any{"content": "new text"})), credentials, "manual", "")
		id, _ = f.put(t, internal)
		f.want(t, one(t, cwlUpdate(id, map[string]any{"content": "new text"})), internal, "manual", "")
	})
	t.Run("a_level_the_model_names", func(t *testing.T) {
		// A higher one holds, and is the write's own: the conversation did not raise it.
		f.want(t, one(t, cwlStore(f.title("named"), map[string]any{"sensitivity": "personal"})), personal, "derived", "")
		id, _ := f.put(t, public)
		f.want(t, one(t, cwlUpdate(id, map[string]any{"content": "x", "sensitivity": "personal"})), personal, "derived", "")
		// A lower one does not.
		f.want(t, one(t, cwlGet(secret), cwlStore(f.title("named"), map[string]any{"sensitivity": "public"})), credentials, "derived", internal)
		f.want(t, one(t, cwlStore(f.title("named"), map[string]any{"sensitivity": "public"})), internal, "default", "")
		id, _ = f.put(t, internal)
		f.want(t, one(t, cwlGet(secret), cwlUpdate(id, map[string]any{"content": "x", "sensitivity": "public"})), credentials, "derived", internal)
		id, _ = f.put(t, personal)
		f.want(t, one(t, cwlUpdate(id, map[string]any{"content": "x", "sensitivity": "public"})), personal, "manual", "")
		// One that is none stages nothing.
		if _, cards := f.turn(t, "", cwlStore(f.title("named"), map[string]any{"sensitivity": "secret"})); len(cards) != 0 {
			t.Errorf("a level that is none was staged: %v", cards)
		}
	})
	t.Run("the_floor_of_the_scope_read", func(t *testing.T) {
		// A public block of tfr:a, whose tenant floors tfr:a to personal: the
		// result counts as personal, and so does what is written from it.
		low, _ := f.put(t, public)
		f.setFloor(t, f.admin, map[string]string{tfrFirst: string(personal)}, tfrHome)
		defer f.setFloor(t, f.admin, map[string]string{}, tfrHome)
		f.want(t, one(t, cwlGet(low), cwlStore(f.title("floored"), nil)), personal, "derived", internal)
	})
	t.Run("a_named_level_routes_the_next_call", func(t *testing.T) {
		// The text is sent to the model again with the result of its store: a row
		// that takes no credentials got the first call and gets no second one.
		h := wcsHandler(t, f.tfrFixture, f.cs, wcsRow("low", cwlModel(t, cwlStore(f.title("named"), map[string]any{"sensitivity": "credentials"})), backends.TrustNoCredentials, 1))
		body := wcsTurn(t, h, f.key, "")
		if len(wcsEvents(t, body, "tool_result")) != 1 || len(wcsEvents(t, body, "backend")) != 1 || !strings.Contains(body, `"code":"no_eligible_backend"`) {
			t.Errorf("want one model call, one result and no eligible backend after it:\n%s", body)
		}
	})
	t.Run("written_beside_the_read", func(t *testing.T) {
		// One answer that reads the credentials block and stores: the text was
		// written without it, and the card says so. The conversation has it by
		// the time of the confirm, and the higher of the two holds.
		h := wcsHandler(t, f.tfrFixture, f.cs, wcsRow("f", cwlModel(t, append(cwlStore(f.title("beside"), nil), cwlGet(secret)...)), backends.TrustFull, 1))
		body := wcsTurn(t, h, f.key, "")
		results := wcsEvents(t, body, "tool_result")
		if len(results) != 2 {
			t.Fatalf("premise: results %v, want 2", results)
		}
		card := results[0]["staged"].(map[string]any)
		if card["sensitivity"] != string(internal) {
			t.Errorf("the card says %v, want internal", card["sensitivity"])
		}
		// The web UI raises the card by the level the events name.
		if s, a, b := wcsEvents(t, body, "session")[0]["max_sensitivity"], results[0]["max_sensitivity"], results[1]["max_sensitivity"]; s != string(public) || a != string(public) || b != string(credentials) {
			t.Errorf("the events put the conversation at %v, %v and %v, want public, public and credentials", s, a, b)
		}
		if b := f.confirm(t, card); b["sensitivity"] != string(credentials) {
			t.Errorf("confirmed at %v, want credentials", b["sensitivity"])
		}
	})
	t.Run("a_store_does_not_raise_its_conversation", func(t *testing.T) {
		// The default level of new blocks says nothing about the conversation:
		// an update staged after a store, and one that waits beside it, take
		// the conversation's level, not that default.
		f.at(credentials)
		defer f.at(internal)
		before, _ := f.put(t, public)
		after, _ := f.put(t, public)
		sid, cards := f.turn(t, "", cwlUpdate(before, map[string]any{"content": "x"}), cwlStore(f.title("new"), nil), cwlUpdate(after, map[string]any{"content": "x"}))
		if len(cards) != 3 {
			t.Fatalf("premise: %d cards, want 3", len(cards))
		}
		f.want(t, cards[0], public, "manual", "")
		f.want(t, cards[1], credentials, "default", "")
		f.want(t, cards[2], public, "manual", "")
		h := wcsHandler(t, f.tfrFixture, f.cs)
		if got := wcsGet(t, h, f.key, sid, "").Session.MaxSensitivity; got != string(public) {
			t.Errorf("the conversation is at %s, want public", got)
		}
		// A secret the model wrote is one, whatever the conversation was.
		sid, _ = f.turn(t, "", cwlStore(f.title("secret"), map[string]any{"content": "aws key AKIA" + "IOSFODNN7EXAMPLX"}))
		if got := wcsGet(t, h, f.key, sid, "").Session.MaxSensitivity; got != string(credentials) {
			t.Errorf("after a staged secret the conversation is at %s, want credentials", got)
		}
		// A store over a block names that block's level on its card: the
		// conversation then holds it.
		_, high := f.put(t, personal)
		sid, cards = f.turn(t, "", cwlStore(high, nil))
		if len(cards) != 1 || cards[0]["sensitivity"] != string(personal) {
			t.Fatalf("premise: cards %v, want one at personal", cards)
		}
		if got := wcsGet(t, h, f.key, sid, "").Session.MaxSensitivity; got != string(personal) {
			t.Errorf("after a store over a personal block the conversation is at %s, want personal", got)
		}
	})
	t.Run("a_confirmed_card_keeps_the_level_it_was_stored_at", func(t *testing.T) {
		low, _ := f.put(t, public)
		beside := f.title("beside")
		sid, cards := f.turn(t, "", cwlUpdate(low, map[string]any{"content": "x"}), cwlStore(beside, nil))
		if len(cards) != 2 {
			t.Fatalf("premise: %d cards, want 2", len(cards))
		}
		f.turn(t, sid, cwlStore("names "+cards[1]["payload_hash"].(string), nil)) // a card that shows another one's hash, never confirmed
		f.confirm(t, cards[0])
		f.confirm(t, cards[1])
		// The same store is staged again (the same hash), the conversation
		// rises, and the second card is confirmed at its new level.
		_, repeat := f.turn(t, sid, cwlStore(beside, nil))
		if len(repeat) != 1 || repeat[0]["payload_hash"] != cards[1]["payload_hash"] {
			t.Fatalf("premise: cards %v of the repeated store, want one with the hash of the first", repeat)
		}
		f.turn(t, sid, cwlGet(secret))
		f.confirm(t, repeat[0])
		noted := map[string]any{}
		for _, m := range wcsGet(t, wcsHandler(t, f.tfrFixture, f.cs), f.key, sid, "").Messages {
			if v, ok := m.Metadata["stored_sensitivity"]; ok {
				noted[fmt.Sprint(m.Seq)] = v
			}
		}
		if len(noted) != 3 || noted["3"] != string(public) || noted["5"] != string(internal) || noted["13"] != string(credentials) {
			t.Errorf("stored levels by message %v; want public on the update (3), internal on the store (5), credentials on its repeat (13) and none on the open card", noted)
		}
	})
	t.Run("a_floor_that_could_not_be_read", func(t *testing.T) {
		// The turn runs at credentials and what it stages is stored there; the
		// conversation itself holds nothing of that level.
		block, _ := f.put(t, public)
		sid, _ := f.turn(t, "", cwlGet(block))
		readable := f.cs
		defer func() { f.cs = readable }()
		var builds atomic.Int64
		f.setFloor(t, f.admin, map[string]string{tfrOnly: string(internal)}, tfrHome)
		f.cs = f.wcsStore(public, 0, &builds)
		f.cs.Snapshot().Pool.DefaultBlockSensitivity = internal
		_, cards := f.turn(t, sid, cwlStore(f.title("unread"), nil))
		f.cs = readable
		if builds.Load() == 0 || len(cards) != 1 {
			t.Fatalf("premise: %d builds of tfr:m, %d cards; want the floor asked for and one card", builds.Load(), len(cards))
		}
		if got := wcsGet(t, wcsHandler(t, f.tfrFixture, f.cs), f.key, sid, "").Session.MaxSensitivity; got != string(public) {
			t.Errorf("the conversation is at %s after a turn whose floor could not be read, want public", got)
		}
		f.want(t, cards[0], credentials, "derived", internal)
	})
}

// Between stage and confirm the conversation can rise: the higher level holds.
// What is not known counts as credentials: the level of a conversation that was
// deleted, and the floor of a card a release before it staged.
func TestWebChatWriteTakesTheHigherLevelAtTheConfirm(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	f := newCWL(t, backends.SensInternal)
	secret, _ := f.put(t, backends.SensCredentials)
	staged := func(t *testing.T) (sid, target string, cards []map[string]any) {
		t.Helper()
		target, _ = f.put(t, backends.SensPublic)
		sid, cards = f.turn(t, "", cwlStore(f.title("rise"), nil), cwlUpdate(target, map[string]any{"content": "x"}))
		if len(cards) != 2 || cards[0]["sensitivity"] != "internal" || cards[1]["sensitivity"] != "public" {
			t.Fatalf("premise: cards %v, want a store at internal and an update at public", cards)
		}
		return sid, target, cards
	}
	confirmed := func(t *testing.T, cards []map[string]any) {
		t.Helper()
		for _, c := range cards {
			b := f.confirm(t, c)
			if l, s := f.stored(t, b["id"].(string)); l != "credentials" || s != "derived" || b["sensitivity"] != "credentials" {
				t.Errorf("%v: stored at %s by %s, answered %v; want credentials by derived", c["op"], l, s, b["sensitivity"])
			}
		}
	}
	t.Run("a_later_turn_reads_a_secret", func(t *testing.T) {
		sid, _, cards := staged(t)
		if got, _ := f.turn(t, sid, cwlGet(secret)); got != sid {
			t.Fatalf("premise: the second turn is of session %s, want %s", got, sid)
		}
		confirmed(t, cards)
	})
	t.Run("the_conversation_never_got_there", func(t *testing.T) {
		// The card's own level holds where the session has none as high: its
		// result was not stored, or the turn ran at credentials because a floor
		// could not be read, which raises no session.
		sid, _ := f.turn(t, "")
		target, _ := f.put(t, backends.SensPublic)
		runner := &chatStageRunner{pool: f.pool, cfg: f.cs, blocktypes: f.reg}
		actx := context.WithValue(ctx, authResultKey, f.key)
		level := chat.StageLevel{Session: sid, Conversation: backends.SensCredentials}
		text := "x"
		var cards []map[string]any
		for _, stage := range []func() (*chat.StagedWrite, string, error){
			func() (*chat.StagedWrite, string, error) {
				return runner.StageWrite(actx, level, "cwl", f.title("bound"), text, nil, nil)
			},
			func() (*chat.StagedWrite, string, error) {
				return runner.StageUpdate(actx, level, target, nil, nil, &text, nil, nil)
			},
		} {
			card, reject, err := stage()
			if err != nil || reject != "" {
				t.Fatalf("stage: %v %q", err, reject)
			}
			cards = append(cards, map[string]any{"op": card.Op, "payload_hash": card.PayloadHash})
		}
		if got := wcsGet(t, wcsHandler(t, f.tfrFixture, f.cs), f.key, sid, "").Session.MaxSensitivity; got != "public" {
			t.Fatalf("premise: the session is at %s, want public", got)
		}
		confirmed(t, cards)
	})
	t.Run("the_conversation_is_gone", func(t *testing.T) {
		sid, _, cards := staged(t)
		if err := store.DeleteSession(ctx, f.pool, sid, tfrFirst); err != nil {
			t.Fatal(err)
		}
		confirmed(t, cards)
	})
	t.Run("a_card_of_an_earlier_release", func(t *testing.T) {
		target, _ := f.put(t, backends.SensPublic)
		var base time.Time
		if err := f.pool.QueryRow(ctx, `SELECT updated_at FROM context_blocks WHERE id = $1::uuid`, target).Scan(&base); err != nil {
			t.Fatal(err)
		}
		var cards []map[string]any
		for _, cw := range []store.CanonicalWrite{
			{Op: "store", Scope: tfrFirst, Category: "cwl", Title: f.title("old card"), Content: "x", Sensitivity: "internal"},
			{Op: "update", ID: target, Scope: tfrFirst, Content: "x", UpdateFields: []string{"content"}, BaseUpdatedAt: base.UTC().Format(time.RFC3339Nano)},
		} {
			hash, payload, err := cw.PayloadHash()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.StagePendingWrite(ctx, f.pool, f.key.ApiKeyID, tfrFirst, cw.Op, "chat", payload, hash, time.Minute); err != nil {
				t.Fatal(err)
			}
			cards = append(cards, map[string]any{"op": cw.Op, "payload_hash": hash})
		}
		confirmed(t, cards)
	})
}

// No other surface has a conversation: a store and an update over REST and
// over MCP, direct and staged, keep the levels they had, and a staged one binds
// neither a floor nor a conversation.
func TestWritesOutsideTheWebChatKeepTheirLevels(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	f := newCWL(t, backends.SensInternal)
	plain := context.WithValue(ctx, authResultKey, f.key)
	flagged := *f.key
	flagged.ConfirmWrites = true
	confirming := context.WithValue(ctx, authResultKey, &flagged)
	cfg := MCPConfig{Pool: f.pool, Cfg: f.cs, Blocktypes: f.reg}

	levelOf := func(t *testing.T, title string) (level, source string) {
		t.Helper()
		if err := f.pool.QueryRow(ctx, `SELECT sensitivity, sensitivity_source FROM context_blocks WHERE title = $1`, title).Scan(&level, &source); err != nil {
			t.Fatalf("read %q: %v", title, err)
		}
		return level, source
	}
	// confirmLast executes the open card of the key.
	confirmLast := func(t *testing.T) {
		t.Helper()
		var hash string
		var bound bool
		if err := f.pool.QueryRow(ctx, `SELECT payload_hash, payload ? 'sensitivity_floor' OR payload ? 'chat_session'
			FROM context_pending_writes WHERE api_key_id = $1::uuid AND consumed_at IS NULL`, f.key.ApiKeyID).Scan(&hash, &bound); err != nil {
			t.Fatal(err)
		}
		if bound {
			t.Error("a card of MCP binds a floor or a conversation")
		}
		f.confirm(t, map[string]any{"payload_hash": hash})
	}
	stores := map[string]func(t *testing.T, title string){
		"rest": func(t *testing.T, title string) {
			raw, _ := json.Marshal(map[string]any{"category": "cwl", "title": title, "content": "x"})
			req := httptest.NewRequest(http.MethodPost, "/api/store", strings.NewReader(string(raw))).WithContext(plain)
			w := httptest.NewRecorder()
			NewStoreHandler(f.pool, f.cs, f.reg).HandleStore(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("store: %d %s", w.Code, w.Body.String())
			}
		},
		"mcp": func(t *testing.T, title string) {
			if res, _, err := mcpStoreHandler(cfg)(plain, nil, storeInput{Category: "cwl", Title: title, Content: "x"}); err != nil || res.IsError {
				t.Fatalf("store: %v %+v", err, res)
			}
		},
		"mcp_staged": func(t *testing.T, title string) {
			if _, _, err := mcpStoreHandler(cfg)(confirming, nil, storeInput{Category: "cwl", Title: title, Content: "x"}); err != nil {
				t.Fatal(err)
			}
			confirmLast(t)
		},
	}
	for name, do := range stores {
		t.Run("store_"+name, func(t *testing.T) {
			title := f.title("outside")
			do(t, title)
			if l, s := levelOf(t, title); l != "internal" || s != "default" {
				t.Errorf("a new block is at %s by %s, want internal by default", l, s)
			}
			_, low := f.put(t, backends.SensPublic)
			do(t, low)
			if l, s := levelOf(t, low); l != "public" || s != "manual" {
				t.Errorf("a block stored over is at %s by %s, want public by manual", l, s)
			}
		})
	}
	text := "new text"
	for name, uctx := range map[string]context.Context{"mcp": plain, "mcp_staged": confirming} {
		t.Run("update_"+name, func(t *testing.T) {
			id, title := f.put(t, backends.SensPublic)
			// A staged update answers as an error by design (mcpStageUpdate).
			if res, _, err := mcpUpdateHandler(cfg)(uctx, nil, updateInput{ID: id, Content: &text}); err != nil || res.IsError != (name == "mcp_staged") {
				t.Fatalf("update: %v %+v", err, res)
			}
			if name == "mcp_staged" {
				confirmLast(t)
			}
			if l, s := levelOf(t, title); l != "public" || s != "manual" {
				t.Errorf("an updated block is at %s by %s, want public by manual", l, s)
			}
		})
	}
	t.Run("update_rest", func(t *testing.T) {
		id, title := f.put(t, backends.SensPublic)
		raw, _ := json.Marshal(map[string]any{"action": "update", "id": id, "data": map[string]any{"content": text}})
		req := httptest.NewRequest(http.MethodPost, "/api/manage", strings.NewReader(string(raw))).WithContext(plain)
		w := httptest.NewRecorder()
		NewManageHandler(f.pool, nil, nil, backends.NewPool(f.pool, nil), nil, nil, nil, f.reg).HandleManage(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("update: %d %s", w.Code, w.Body.String())
		}
		if l, s := levelOf(t, title); l != "public" || s != "manual" {
			t.Errorf("an updated block is at %s by %s, want public by manual", l, s)
		}
	})
}
