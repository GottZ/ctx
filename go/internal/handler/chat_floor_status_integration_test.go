//go:build integration

// Issue #750, the stored tool results of a web chat under a later floor (the
// owner's decision of 2026-12-21: the user may go on, a status line at the
// input warns, no dialog, no block). Through the production handlers
// (POST /api/chat/stream, GET /api/chat/sessions/{id}) on the fixture of
// TestTenantFloorHoldsForEveryKey: a key of tenant tfr (home tfr:a) chats on
// two chat rows, one that takes public only (first in the chain) and one
// that takes internal. The model calls ctx_get on a public block of tfr:a,
// and the result is stored at public. Then tfr's admin floors tfr:a to
// internal. The session's detail now names the stored result as sent below
// its floor; the next turn still runs and sends it as stored, its call on the
// public row is marked in llmlog and its call on the internal row is not;
// the stored result keeps its level. With tfr's floor unreadable the detail
// says so, and a turn goes only to a row that takes credentials, its rows
// marked. The stream's usage event carries the run's duration (the closing
// call's included), the backend event and the stored answer the row's window.
//
// RED on origin/root 68679c09 (with a type-only stub of chat.FloorCheck): the
// detail carries no floor_check, the usage event no duration_ms, the backend
// event and the stored answer no window.
//
//	go test -tags=integration ./internal/handler/ -run TestWebChatStatusLineSignals -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/chat"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/settings"
)

// wcsStore is the fixture's configuration store with the web chat on,
// defQuery as the default query level (the level a turn of the web UI
// takes) and, when maxIter > 0, that many tool iterations. A non-nil builds
// makes the generation of tfr:m fail, as failingStore does.
func (f *tfrFixture) wcsStore(defQuery backends.Sensitivity, maxIter int, builds *atomic.Int64) *config.Store {
	base := bw2Config()
	base.WebChat = config.Defaults().WebChat
	if maxIter > 0 {
		base.WebChat.MaxIterations = maxIter
	}
	base.Pool.DefaultQuerySensitivity = defQuery
	cs := config.NewStore(base)
	ov := settings.TenantOverlay(f.pool)
	cs.SetOverlay(func(ctx context.Context, base *config.Config, scope string) (*config.Config, error) {
		if builds != nil && scope == tfrHome {
			builds.Add(1)
			return nil, errors.New("tfr: injected build failure")
		}
		return ov(ctx, base, scope)
	})
	return cs
}

// wcsRow is a chat row on llm with trust and priority, window 8192.
func wcsRow(id string, llm *chatLLM, trust backends.Trust, priority int) backends.Backend {
	return backends.Backend{ID: id, Name: "wcs-" + id, Host: llm.srv.URL, Model: "m", NumCtx: 8192,
		Trust: trust, Roles: []string{backends.RoleChat}, Enabled: true, Priority: priority}
}

// wcsHandler is the production chat handler on cs over rows.
func wcsHandler(t *testing.T, f *tfrFixture, cs ConfigStore, rows ...backends.Backend) *ChatHandler {
	t.Helper()
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest(rows)
	return NewChatHandler(f.pool, cs, bpool, nil, nil, f.reg, snapshotTestAdmitter(t))
}

// wcsTurn posts one turn at public as ar and returns the SSE body.
func wcsTurn(t *testing.T, h *ChatHandler, ar *auth.AuthResult, sessionID string) string {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"session_id": sessionID, "message": "what does the block say?", "sensitivity": "public"})
	req := httptest.NewRequest(http.MethodPost, "/api/chat/stream", strings.NewReader(string(raw))).
		WithContext(context.WithValue(context.Background(), authResultKey, ar))
	w := httptest.NewRecorder()
	h.HandleStream(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("turn: %d %s", w.Code, w.Body.String())
	}
	return w.Body.String()
}

// wcsEvents are the data payloads of the events named typ in an SSE body.
func wcsEvents(t *testing.T, body, typ string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, frame := range strings.Split(body, "\n\n") {
		ev, data, ok := strings.Cut(frame, "\ndata: ")
		if !ok || strings.TrimPrefix(ev, "event: ") != typ {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(data), &m); err != nil {
			t.Fatalf("event %s: %v", typ, err)
		}
		out = append(out, m)
	}
	return out
}

// wcsDetail is GET /api/chat/sessions/{id} as ar.
type wcsDetail struct {
	Session struct {
		MaxSensitivity string `json:"max_sensitivity"`
	} `json:"session"`
	Messages []struct {
		Seq         int            `json:"seq"`
		Role        string         `json:"role"`
		Sensitivity string         `json:"sensitivity"`
		Metadata    map[string]any `json:"metadata"`
	} `json:"messages"`
	FloorCheck *chat.FloorCheck `json:"floor_check"`
}

func wcsGet(t *testing.T, h *ChatHandler, ar *auth.AuthResult, id, query string) wcsDetail {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/chat/sessions/"+id+query, nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", id)
	r = r.WithContext(context.WithValue(context.WithValue(r.Context(), chi.RouteCtxKey, rctx), authResultKey, ar))
	w := httptest.NewRecorder()
	h.HandleGetSession(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("detail: %d %s", w.Code, w.Body.String())
	}
	var d wcsDetail
	if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d.FloorCheck == nil {
		t.Fatalf("detail carries no floor_check: %s", w.Body.String())
	}
	return d
}

// wcsMarks counts the session's web-chat llmlog rows: those whose
// metadata.history_floor has state and (when set) floor, and those without.
func (f *tfrFixture) wcsMarks(t *testing.T, sid, state, floor string) (marked, unmarked int) {
	t.Helper()
	ctx := context.Background()
	if err := llmlog.Settle(ctx, f.pool); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE metadata->'history_floor'->>'state' = $2
		AND ($3 = '' OR metadata->'history_floor'->>'floor' = $3)), count(*) FILTER (WHERE NOT metadata ? 'history_floor')
		FROM context_llm_log WHERE pipeline = 'web-chat' AND metadata->>'session_id' = $1`, sid, state, floor).Scan(&marked, &unmarked); err != nil {
		t.Fatal(err)
	}
	return marked, unmarked
}

func TestWebChatStatusLineSignals(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := tfrSetup(t)
	const title = "wcs block of tfr:a"
	id := f.block(t, tfrFirst, title)
	reader := f.key(t, "wcs-chat", tfrFirst, nil, f.tenant, auth.RoleMember)
	cs := f.wcsStore(backends.SensPublic, 0, nil)
	llm := newChatLLM(t, id)
	h := wcsHandler(t, f, cs, wcsRow("p", llm, backends.TrustPublic, 2), wcsRow("n", llm, backends.TrustNonPersonal, 1))

	first := wcsTurn(t, h, reader, "")
	sess := wcsEvents(t, first, "session")
	if len(sess) != 1 || !llm.got("body of "+title) || len(wcsEvents(t, first, "done")) != 1 {
		t.Fatalf("premise: the first turn did not send the tool result of %q:\n%s", title, first)
	}
	sid := sess[0]["session_id"].(string)

	t.Run("usage_and_window", func(t *testing.T) {
		usage := wcsEvents(t, first, "usage")
		if len(usage) != 2 {
			t.Fatalf("usage events %v: want one per model call", usage)
		}
		for _, u := range usage {
			if _, ok := u["duration_ms"].(float64); !ok {
				t.Errorf("usage event %v carries no duration_ms", u)
			}
		}
		for _, b := range wcsEvents(t, first, "backend") {
			if b["window"] != float64(8192) {
				t.Errorf("backend event %v: want window 8192", b)
			}
		}
		answers := 0
		for _, m := range wcsGet(t, h, reader, sid, "").Messages {
			if m.Role == "assistant" {
				answers++
				if m.Metadata["window"] != float64(8192) {
					t.Errorf("stored answer metadata %v: want window 8192", m.Metadata)
				}
			}
		}
		if answers != 2 {
			t.Errorf("stored answers %d, want 2", answers)
		}
	})

	if fc := wcsGet(t, h, reader, sid, "").FloorCheck; fc.State != chat.FloorOK {
		t.Fatalf("premise: before the floor the check is %+v, want ok", fc)
	}
	f.setFloor(t, f.admin, map[string]string{tfrFirst: string(backends.SensInternal)}, tfrHome)

	want := chat.FloorCheck{State: chat.FloorBelow, Results: 1, Floor: backends.SensInternal, Route: backends.SensPublic, Scopes: []string{tfrFirst}}
	for _, q := range []string{"", "?limit=1"} { // a page of the history is checked over all of it
		if got := wcsGet(t, h, reader, sid, q).FloorCheck; got.State != want.State || got.Results != want.Results ||
			got.Floor != want.Floor || got.Route != want.Route || strings.Join(got.Scopes, ",") != tfrFirst {
			t.Errorf("floor check after the floor row (query %q) %+v, want %+v", q, *got, want)
		}
	}
	// A web UI turn at internal by default sends nothing below the floor.
	if got := wcsGet(t, wcsHandler(t, f, f.wcsStore(backends.SensInternal, 0, nil)), reader, sid, "").FloorCheck; got.State != chat.FloorOK ||
		got.Route != backends.SensInternal {
		t.Errorf("floor check for a default query level of internal %+v, want ok at internal", *got)
	}

	// The second turn: the model calls ctx_get again. Its first call goes to
	// the public row with the stored result; the new result takes the floor,
	// so its second call goes to the internal row.
	llm2 := newChatLLM(t, id)
	h2 := wcsHandler(t, f, cs, wcsRow("p", llm2, backends.TrustPublic, 2), wcsRow("n", llm2, backends.TrustNonPersonal, 1))
	second := wcsTurn(t, h2, reader, sid)
	if llm2.calls() != 2 || len(wcsEvents(t, second, "done")) != 1 {
		t.Fatalf("the second turn made %d model calls, want 2 and done:\n%s", llm2.calls(), second)
	}
	llm2.mu.Lock()
	sent := llm2.bodies[0]
	llm2.mu.Unlock()
	if !strings.Contains(sent, "body of "+title) {
		t.Error("the second turn did not send the stored tool result: the owner's decision keeps the chat going as before")
	}
	if b := wcsEvents(t, second, "backend"); len(b) != 2 || b[0]["backend"] != "wcs-p" || b[1]["backend"] != "wcs-n" {
		t.Fatalf("premise: the second turn's rows %v, want wcs-p then wcs-n", b)
	}

	after := wcsGet(t, h, reader, sid, "")
	for _, m := range after.Messages {
		if m.Seq == 3 && (m.Role != "tool" || m.Sensitivity != string(backends.SensPublic)) {
			t.Errorf("the first stored tool result is %s %s after the check, want tool public (unchanged)", m.Role, m.Sensitivity)
		}
	}
	if fc := after.FloorCheck; fc.State != chat.FloorOK || fc.Route != backends.SensInternal {
		t.Errorf("floor check after a result at the floor raised the session %+v, want ok at internal", *fc)
	}
	if marked, unmarked := f.wcsMarks(t, sid, chat.FloorBelow, string(backends.SensInternal)); marked != 1 || unmarked != 3 {
		t.Errorf("llmlog rows of the session: %d marked, %d unmarked; want the second turn's call on the public row marked, its call on the internal row and the first turn's two not", marked, unmarked)
	}

	t.Run("floor_unreadable", func(t *testing.T) {
		var builds atomic.Int64
		failing := f.wcsStore(backends.SensPublic, 1, &builds)
		fh := wcsHandler(t, f, failing, wcsRow("p", llm, backends.TrustPublic, 2), wcsRow("n", llm, backends.TrustNonPersonal, 1))
		fc := wcsGet(t, fh, reader, sid, "").FloorCheck
		if builds.Load() == 0 {
			t.Fatal("premise: the check never asked for the generation of tfr:m")
		}
		if fc.State != chat.FloorUnreadable {
			t.Errorf("floor check with tfr's floor unreadable %+v, want unreadable", *fc)
		}

		// In doubt nothing goes below the floor: no row here takes credentials.
		calls := llm.calls()
		body := wcsTurn(t, fh, reader, sid)
		if llm.calls() != calls || !strings.Contains(body, `"code":"no_eligible_backend"`) {
			t.Errorf("with the floor unreadable a turn reached a row below credentials (%d calls):\n%s", llm.calls()-calls, body)
		}

		// A full-trust row takes it; one tool iteration, then the closing call.
		llm3 := newChatLLM(t, id)
		body = wcsTurn(t, wcsHandler(t, f, failing, wcsRow("f", llm3, backends.TrustFull, 1)), reader, sid)
		usage := wcsEvents(t, body, "usage")
		if llm3.calls() != 2 || len(usage) != 2 || usage[1]["iteration"] != float64(2) {
			t.Fatalf("want a tool call and the closing call, each with a usage event: %d calls, usage %v\n%s", llm3.calls(), usage, body)
		}
		if _, ok := usage[1]["duration_ms"].(float64); !ok {
			t.Errorf("the closing call's usage event %v carries no duration_ms", usage[1])
		}
		if marked, _ := f.wcsMarks(t, sid, chat.FloorUnreadable, ""); marked != 2 {
			t.Errorf("%d llmlog rows marked unreadable, want the turn's two", marked)
		}
	})
}
