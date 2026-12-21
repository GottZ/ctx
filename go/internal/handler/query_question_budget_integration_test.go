//go:build integration

// Issue #745, point 3: a question that does not fit the synthesis prompt's
// budget beside its system prompt is refused like a question over the 10 KB
// limit, with a 400 and its own message, not the generic `synthesis failed`
// of a fault. On the synthesis path the keepalive has committed the 200
// before the synthesis, so the body carries the refusal (success:false).
// When the prompt does not fit even without its question (a window smaller
// than the system prompt), the question is not the cause, and the answer
// stays the generic one.
//
// Base: `synthesis failed` for both.
//
//	go test -tags=integration ./internal/handler/ -run TestQueryQuestionOverTheSynthesisBudget -count=1 -v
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

func TestQueryQuestionOverTheSynthesisBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	for _, tc := range []struct {
		name   string
		numCtx int
		query  string
		want   string
	}{
		// 2 500 quotes render as 15 000 runes; the 8 192-token window holds
		// a prompt of 14 745, the system prompt alone far less.
		{"the question does not fit", 8192, bfsForeignTitle + " " + strings.Repeat(`"`, 2500), "Query too long for synthesis"},
		// 512 tokens hold 921 runes, less than the system prompt.
		{"the prompt does not fit without it", 512, bfsForeignTitle, "synthesis failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, rec := bfsSetup(t), ownfNewRecorder(t)
			granted := ownfGrantedCaller(t, f)
			f.write(t, f.foreignCtx, bfsForeignTitle)

			base := bw2Config()
			base.EmbedBackfill.SyncCap = 4
			base.EmbedBackfill.Interval = 15 * time.Second
			cs := config.NewStore(base)
			cs.SetOverlay(settings.TenantOverlay(f.pool))
			bpool := backends.NewPool(nil, nil)
			bpool.SeedSnapshotForTest([]backends.Backend{
				{ID: "e", Name: "qb-embed", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
					Model: "test-embed", Trust: backends.TrustNoCredentials, Enabled: true, Priority: 1,
					Roles: []string{backends.RoleEmbed}},
				{ID: "t", Name: "qb-translate", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
					Model: "test-chat", Trust: backends.TrustFull, Enabled: true, Priority: 1,
					Roles: []string{backends.RoleTranslate}},
				{ID: "s", Name: "qb-synthesis", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
					Model: "test-chat", Trust: backends.TrustFull, Enabled: true, Priority: 1,
					NumCtx: tc.numCtx, Roles: []string{backends.RoleSynthesis}},
			})
			h := NewQueryHandler(f.pool, ownfConfigStore{Store: cs, request: base}, bpool, nil, f.reg, snapshotTestAdmitter(t))
			raw, _ := json.Marshal(map[string]any{"query": tc.query, "synthesize": true, "sensitivity": "public"})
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
			if body["success"] != false || body["error"] != tc.want {
				t.Errorf("status %d, body %v; want success false, error %q", w.Code, body, tc.want)
			}
		})
	}
}
