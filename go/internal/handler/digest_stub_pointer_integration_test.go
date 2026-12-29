//go:build integration

// The pointer the topic map becomes with digest.mode=stub (issue #342): the
// command in its text, run as it stands through the CLI against the production
// search handler, finds the root map of its scope.
//
//	go test -tags=integration ./internal/handler/ -run TestDigestStubPointer -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestDigestStubPointerFindsTheRootMap(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	for _, v := range config.EnvVars() {
		t.Setenv(v, "")
	}
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)

	// The reader's own scope first, then more scopes than a page has rows: their
	// maps are newer.
	scopes := []string{"private"}
	for i := range store.SearchDefaultLimit + 2 {
		scopes = append(scopes, fmt.Sprintf("team-%02d", i))
	}
	ar := &auth.AuthResult{IsValid: true, ApiKeyID: wdKeyID, HomeScope: "private", ReadScopes: scopes}

	for _, lang := range []string{"de", "en"} {
		cfg := wdDigestConfig()
		cfg.Digest.Mode = "stub"
		cfg.Dream.Language = lang
		digests := NewDigestHandler(pool, reg, staticConfigStore{cfg: cfg})
		for _, scope := range scopes {
			if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope)
				VALUES ('learnings', $1, 'body', $2)`, "stub pointer fixture "+lang, scope); err != nil {
				t.Fatalf("seed: %v", err)
			}
			writer := &auth.AuthResult{IsValid: true, ApiKeyID: wdKeyID, HomeScope: scope, ReadScopes: []string{scope}}
			rec := httptest.NewRecorder()
			digests.HandleDigest(rec, httptest.NewRequestWithContext(context.WithValue(ctx, authResultKey, writer),
				http.MethodPost, "/api/digest", strings.NewReader(`{"trigger":"manual"}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("digest of %s: %d %s", scope, rec.Code, rec.Body)
			}
		}
		stub, found, err := store.MapBlockContent(ctx, pool, "index", "topic-map-private", "private")
		if err != nil || !found {
			t.Fatalf("no stub: %v", err)
		}
		_, command, _ := strings.Cut(stub.Content, "  ctx ")
		command, _, ok := strings.Cut(command, " ·")
		if !ok {
			t.Fatalf("the stub names no command:\n%s", stub.Content)
		}
		args := strings.Fields(command)

		for _, on := range []bool{false, true} {
			r := chi.NewRouter()
			r.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, rq *http.Request) {
					next.ServeHTTP(w, rq.WithContext(context.WithValue(rq.Context(), authResultKey, ar)))
				})
			})
			r.Post("/api/search", NewSearchHandler(pool, staticConfigStore{cfg: &config.Config{
				Search: config.SearchConfig{LeaveOutNeverRanked: on}}}, reg).HandleSearch)
			srv := httptest.NewServer(r)
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			t.Setenv("CTX_BASE_URL", srv.URL)
			t.Setenv("CTX_KEY", "fixture-key")

			out, errOut, err := i408RunCLI(t, nil, args...)
			srv.Close()
			var answer struct {
				Results []struct {
					Title string `json:"title"`
				} `json:"results"`
			}
			if err == nil {
				err = json.Unmarshal([]byte(out), &answer)
			}
			if err != nil {
				t.Fatalf("`ctx %s`: %v\n%s", command, err, errOut)
			}
			if len(answer.Results) != 1 || answer.Results[0].Title != "root-map-private" {
				t.Errorf("leave_out_never_ranked=%t: `ctx %s` found %+v, want root-map-private alone", on, command, answer.Results)
			}
		}
	}
}
