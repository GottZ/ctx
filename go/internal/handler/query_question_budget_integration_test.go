//go:build integration

// Issue #745, point 3: a question that fits the window of no row that can
// serve its synthesis is refused with a 400 of its own (error_code
// query_over_window, over_window naming the window in tokens, as the /v1
// routes name it in error.over_window) before the query does any work, so
// the status travels. Where only the finished source set decides (a source
// raises the required sensitivity off the one row that holds the question),
// the keepalive has committed the 200 and the body carries the same refusal.
// A prompt that does not fit even without its question (a window smaller than
// the system prompt) is not the question's fault and stays generic.
//
// Base: `synthesis failed` in a 200 for all of them, after the translation,
// the embed and the search; since #786 `Query too long for synthesis` without
// a code, in a 200 as well.
//
//	go test -tags=integration ./internal/handler/ -run TestQueryQuestionOverTheSynthesisWindow -count=1 -v
package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
)

func TestQueryQuestionOverTheSynthesisWindow(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	// 2 500 quotes render as 15 000 runes; the 8 192-token window holds a
	// prompt of 14 745, the system prompt alone far less.
	dense := bfsForeignTitle + " " + strings.Repeat(`"`, 2500)
	row := func(name string, numCtx, prio int, trust backends.Trust) backends.Backend {
		return backends.Backend{ID: name, Name: name, Protocol: backends.ProtocolOllama, Model: "test-chat",
			Trust: trust, Enabled: true, Priority: prio, NumCtx: numCtx, Roles: []string{backends.RoleSynthesis}}
	}
	for _, tc := range []struct {
		name       string
		rows       []backends.Backend
		query      string
		synthesize bool
		status     int
		wantError  string // "" for an answer
		window     float64
		worked     bool // the query reached a backend before it was refused
	}{
		{"no row holds it", []backends.Backend{row("s", 8192, 1, backends.TrustFull)}, dense, true,
			http.StatusBadRequest, "Query too long for synthesis", 8192, false},
		{"the largest window is the one named", []backends.Backend{row("s", 8192, 1, backends.TrustFull), row("t", 4096, 2, backends.TrustFull)}, dense, true,
			http.StatusBadRequest, "Query too long for synthesis", 8192, false},
		// The question is served although a fallback row cannot hold it.
		{"one row holds it", []backends.Backend{row("big", 393216, 2, backends.TrustFull), row("small", 8192, 1, backends.TrustFull)}, dense, true,
			http.StatusOK, "", 0, true},
		// The large row may not see the found block (personal): what is left
		// cannot hold the question.
		{"the sources take the row that holds it", []backends.Backend{row("big", 393216, 2, backends.TrustPublic), row("small", 8192, 1, backends.TrustFull)}, dense, true,
			http.StatusOK, "Query too long for synthesis", 8192, true},
		{"without a synthesis nothing is refused", []backends.Backend{row("s", 8192, 1, backends.TrustFull)}, dense, false,
			http.StatusOK, "", 0, true},
		// 512 tokens hold 921 runes, less than the system prompt.
		{"the prompt does not fit without it", []backends.Backend{row("s", 512, 1, backends.TrustFull)}, bfsForeignTitle, true,
			http.StatusOK, "synthesis failed", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, rec := bfsSetup(t), ownfNewRecorder(t)
			granted := ownfGrantedCaller(t, f)
			f.write(t, f.foreignCtx, bfsForeignTitle)
			if _, err := f.pool.Exec(granted, `UPDATE context_blocks SET sensitivity = 'personal' WHERE title = $1`, bfsForeignTitle); err != nil {
				t.Fatal(err)
			}

			base := bw2Config()
			base.EmbedBackfill.SyncCap = 4
			base.EmbedBackfill.Interval = 15 * time.Second
			base.Pool.DefaultQuerySensitivity = backends.SensPublic // the question names public, no request goes below this
			cs := config.NewStore(base)
			cs.SetOverlay(settings.TenantOverlay(f.pool))
			rows := []backends.Backend{
				{ID: "e", Name: "qb-embed", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
					Model: "test-embed", Trust: backends.TrustNoCredentials, Enabled: true, Priority: 1,
					Roles: []string{backends.RoleEmbed}},
			}
			for _, r := range tc.rows {
				r.Host = rec.srv.URL
				rows = append(rows, r)
			}
			bpool := backends.NewPool(nil, nil)
			bpool.SeedSnapshotForTest(rows)
			h := NewQueryHandler(f.pool, ownfConfigStore{Store: cs, request: base}, bpool, nil, f.reg, snapshotTestAdmitter(t))
			raw, _ := json.Marshal(map[string]any{"query": tc.query, "synthesize": tc.synthesize, "sensitivity": "public"})
			if len(tc.query) > 10*1024 {
				t.Fatalf("premise: the question (%d bytes) is within the 10 KB limit", len(tc.query))
			}
			req := httptest.NewRequest(http.MethodPost, "/api/query", strings.NewReader(string(raw))).WithContext(granted)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.HandleQuery(w, req)
			var body map[string]any
			if err := json.Unmarshal([]byte(strings.TrimSpace(w.Body.String())), &body); err != nil {
				t.Fatalf("decode %q: %v", w.Body.String(), err)
			}
			if w.Code != tc.status {
				t.Errorf("status %d, want %d (body %v)", w.Code, tc.status, body)
			}
			got, _ := body["error"].(string)
			if got != tc.wantError || (body["success"] == true) != (tc.wantError == "") {
				t.Errorf("body %v; want error %q", body, tc.wantError)
			}
			if tc.window > 0 && (body["error_code"] != queryOverWindowCode || body["over_window"] != tc.window) {
				t.Errorf("body %v; want error_code %s and over_window %v", body, queryOverWindowCode, tc.window)
			}
			if tc.window == 0 && (body["error_code"] != nil || body["over_window"] != nil) {
				t.Errorf("body %v; want neither an error_code nor over_window", body)
			}
			if worked := rec.received(bfsForeignTitle); worked != tc.worked {
				t.Errorf("a backend was called: %v, want %v", worked, tc.worked)
			}
		})
	}
}
