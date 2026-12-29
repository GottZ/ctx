package oai_test

// Issue #785 at the chat route: a row whose api_key_ref did not resolve at
// the last reload answers 401 next to a row the prompt is over. When the
// lookup got no answer, the client is told to retry — the 401 started a
// reload that may bring the key —, and the retry is served once it did. When
// the lookup answered that there is no key, no retry brings one: 400.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v5"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/oai"
)

// rowSource answers a pool reload with rows and no profile or register row.
type rowSource []backends.Backend

func (s rowSource) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	switch {
	case strings.Contains(sql, "FROM context_backends"):
		out := pgxmock.NewRows([]string{"id", "name", "base_url", "protocol", "provider_class", "api_key_ref", "trust", "locality", "roles",
			"model_map", "timeouts", "num_ctx", "priority", "enabled", "extra_headers", "extra_body", "limits", "metadata", "scope"})
		for _, b := range s {
			var ref *string
			if b.APIKeyRef != "" {
				ref = &b.APIKeyRef
			}
			md, err := json.Marshal(b.Metadata)
			if err != nil {
				return nil, err
			}
			numCtx := b.NumCtx
			out.AddRow(b.ID, b.Name, b.Host, string(b.Protocol), b.ProviderClass, ref, string(b.Trust), b.Locality, b.Roles,
				[]byte(`{"default":"`+b.Model+`"}`), []byte(`{}`), &numCtx, b.Priority, b.Enabled, []byte(`{}`), []byte(`{}`), []byte(`{}`), md, b.Scope)
		}
		return out.Kind(), nil
	case strings.Contains(sql, "FROM context_disable_profile_backends"):
		return pgxmock.NewRows([]string{"profile_id", "backend_id"}).Kind(), nil
	case strings.Contains(sql, "FROM context_disable_profiles"):
		return pgxmock.NewRows([]string{"id", "name", "label", "description", "active", "reserved", "scope"}).Kind(), nil
	default:
		return pgxmock.NewRows([]string{"model_key", "query_prefix", "document_prefix", "native_dims", "stored_dims", "matryoshka"}).Kind(), nil
	}
}

func TestChatARowWithoutItsKeyIsOpenWhileALookupMayBringIt(t *testing.T) {
	passing := errors.New("secrets: load sealed row: a passing error")
	absent := fmt.Errorf("%w: secrets: no such secret", backends.ErrNoKey)
	for _, tc := range []struct {
		name string
		// first and second are what the lookup of the first reload and of the
		// one the 401 starts answer (nil: the key).
		first, second error
		want          [2]int
	}{
		{"the lookup got no answer, the reload brings the key", passing, nil, [2]int{http.StatusServiceUnavailable, http.StatusOK}},
		{"the lookup gets no answer twice", passing, passing, [2]int{http.StatusServiceUnavailable, http.StatusServiceUnavailable}},
		{"there is no key", absent, absent, [2]int{http.StatusBadRequest, http.StatusBadRequest}},
		{"there was no key, the reload brings it", absent, nil, [2]int{http.StatusBadRequest, http.StatusOK}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud, engine := newUpstream(t, answerSGLang), newUpstream(t, answerSGLang)
			cloud.setRespond(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer the-key" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, answerSGLang)
			})
			keyed := floorRow(cloud, "cloud", 20, 0, false)
			keyed.APIKeyRef = "cloud-key"
			rows := []backends.Backend{keyed, floorRow(engine, "engine", 10, 1000, true)}

			var lookups atomic.Int64
			pool := backends.NewPool(rowSource(rows), func(context.Context, string, string, string) (string, error) {
				err := tc.second
				if lookups.Add(1) == 1 {
					err = tc.first
				}
				if err != nil {
					return "", err
				}
				return "the-key", nil
			})
			if err := pool.Reload(t.Context()); err != nil {
				t.Fatal(err)
			}
			r := newChatRig(t, rows, 4, 1, func(r *chatRig) { r.pool, r.deps.Pool = pool, pool })

			answer := func(n int) {
				t.Helper()
				a := r.post(t, wordsBody("chat", 1500))
				if a.status != tc.want[n] {
					t.Fatalf("answer %d: %d %s, want %d", n+1, a.status, a.body, tc.want[n])
				}
				if a.status == http.StatusOK {
					return
				}
				wantCode, wantRetry := oai.CodeUpstreamUnavailable, "true"
				if a.status == http.StatusBadRequest {
					wantCode, wantRetry = oai.CodeContextLengthExceeded, "false"
				}
				if code, _, _ := a.envelope(t); code != wantCode || a.header.Get("x-should-retry") != wantRetry {
					t.Fatalf("answer %d: %s, x-should-retry %q, want %s and %s", n+1, a.body, a.header.Get("x-should-retry"), wantCode, wantRetry)
				}
			}
			answer(0)
			if rec := r.rows.all(); len(rec) != 1 || rec[0].Err == nil || rec[0].Attempts[0].Class != "key_unresolved" ||
				(tc.want[0] == http.StatusServiceUnavailable && rec[0].Err.Class != "key_unresolved") {
				t.Errorf("llmlog rows %+v, want one whose attempt is key_unresolved", rec)
			}
			// The reload the 401 started has published: its snapshot is the
			// second.
			for end := time.Now().Add(10 * time.Second); lookups.Load() < 2 || (tc.second == nil && pool.Snapshot()[0].KeyUnresolved()); time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("10 s after the 401 no reload has looked for the key")
				}
			}
			answer(1)
			if n := lookups.Load(); n != 2 {
				t.Errorf("%d lookups of the key, want 2: the first reload's and one more", n)
			}
			if engine.hits.Load() != 0 {
				t.Errorf("the declaring row was called %d times, want 0", engine.hits.Load())
			}
		})
	}
}
