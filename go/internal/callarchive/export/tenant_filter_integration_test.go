//go:build integration

package export_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/export"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestExportOfOneTenant (#677, review F3): two tenants recorded through the
// tap (the production writer); the export with -tenant (and with -scope) of
// one holds no row and no text of the other, and an export without a filter
// says how many tenants the file mixes.
func TestExportOfOneTenant(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	tenant := func(slug string, scopes ...string) string {
		tn, err := store.CreateTenant(ctx, pool, slug, slug)
		if err != nil {
			t.Fatal(err)
		}
		for _, sc := range scopes {
			if _, err := store.AssignTenantScope(ctx, pool, tn.ID, sc, nil); err != nil {
				t.Fatal(err)
			}
		}
		return tn.ID
	}
	a := tenant("xp-a", "xp-a1", "xp-a2")
	b := tenant("xp-b", "xp-b1")
	// The calls show no block: each is anchored by a caller whose home is its
	// first scope (callarchive.Call.Anchored).
	homeTenant := map[string]string{"xp-a1": a, "xp-a2": a, "xp-b1": b}
	pol := record.Policy{Record: true, Tenants: map[string]bool{a: true, b: true}, Pipelines: map[string]bool{"guard-verdict": true},
		MaxSensitivity: "credentials", MaxBytes: 1 << 30, PipelineShare: 1}
	rec := record.New(record.Options{Pool: pool, Policy: func() record.Policy { return pol }})
	record.Install(rec)
	t.Cleanup(func() { record.Install(nil) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, _ = w.Write(append([]byte("answer to "), body...)) // echoes the prompt: its text is in the answer too
	}))
	defer srv.Close()
	call := func(text string, scopes ...string) {
		t.Helper()
		c := callarchive.NewCall("guard-verdict")
		c.Scopes, c.Sensitivity = scopes, "internal"
		c.HomeScope, c.HomeTenant = scopes[0], homeTenant[scopes[0]]
		body := []byte(`{"messages":[{"role":"user","content":"` + text + `"}]}`)
		req, _ := http.NewRequestWithContext(callarchive.WithCall(ctx, c), http.MethodPost, srv.URL+"/v1/chat/completions", bytes.NewReader(body))
		resp, err := httpx.DoRetryOnce(srv.Client(), req, body, httpx.WireOpenAIChat)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
	call("TEXT-OF-A-ONE", "xp-a1")
	call("TEXT-OF-A-TWO", "xp-a2")
	call("TEXT-OF-B", "xp-b1")
	call("TEXT-OF-A-AND-B", "xp-a1", "xp-b1")
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := rec.Settle(sctx); err != nil {
		t.Fatal(err)
	}

	exportOf := func(opts export.Options) (string, export.Counts) {
		t.Helper()
		opts.IncludeCredentials = true
		var out bytes.Buffer
		if _, err := export.Export(ctx, pool, &out, opts); err != nil {
			t.Fatal(err)
		}
		_, rows, trailer, raw := readArchive(t, out.Bytes())
		// The contents stand in the file as JSON text; decode every row's
		// request and response so that a text check sees them as they were.
		var all strings.Builder
		all.Write(raw)
		for _, r := range rows {
			for _, k := range []string{"request", "response"} {
				all.Write(content(t, r, k))
			}
		}
		return all.String(), counts(t, trailer)
	}

	text, c := exportOf(export.Options{TenantID: a})
	if c.Rows != 2 || c.Tenants != 1 || strings.Contains(text, "TEXT-OF-B") || !strings.Contains(text, "TEXT-OF-A-ONE") || !strings.Contains(text, "TEXT-OF-A-TWO") {
		t.Errorf("-tenant A: rows %d tenants %d, B's text in it %v — want A's two own rows only (the mixed row shows B)", c.Rows, c.Tenants, strings.Contains(text, "TEXT-OF-B"))
	}
	if strings.Contains(text, base64.StdEncoding.EncodeToString([]byte("TEXT-OF-B"))) {
		t.Error("-tenant A: B's text in the file as base64")
	}
	text, c = exportOf(export.Options{Scopes: []string{"xp-b1"}})
	if c.Rows != 1 || strings.Contains(text, "TEXT-OF-A") {
		t.Errorf("-scope xp-b1: rows %d, A's text in it %v — want B's own row only", c.Rows, strings.Contains(text, "TEXT-OF-A"))
	}
	_, c = exportOf(export.Options{})
	if c.Rows != 4 || c.Tenants != 2 {
		t.Errorf("no filter: rows %d tenants %d, want 4 rows of 2 tenants", c.Rows, c.Tenants)
	}
	var shown bytes.Buffer
	sum, err := export.Show(ctx, pool, &shown, export.Options{TenantID: b, IncludeCredentials: true}, export.ShowOptions{Content: true, ContentMax: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Counts.Rows != 1 || sum.Counts.Tenants != 1 || strings.Contains(shown.String(), "TEXT-OF-A") || !strings.Contains(shown.String(), "TEXT-OF-B") {
		t.Errorf("show -tenant B: rows %d tenants %d, A's text in it %v", sum.Counts.Rows, sum.Counts.Tenants, strings.Contains(shown.String(), "TEXT-OF-A"))
	}
	if _, err := export.Export(ctx, pool, io.Discard, export.Options{TenantID: "not-a-uuid"}); err == nil {
		t.Error("a tenant id that is not a uuid was accepted")
	}
}
