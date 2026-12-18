//go:build integration

package export_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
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

// The request headers in the export and in show (issue #697). The rows come
// from the recorder (the production writer) at each level of
// archive.headers, plus one row in the form a writer of 204 leaves (response
// headers, no level). A row that holds a credential-carrying header's value
// — the backend key at the level all — or headers nobody classified needs
// -include-credentials like a credentials row; the summary and the trailer
// count it either way. show without -content prints header names and
// lengths, never a value.
//
//	go test -tags=integration ./internal/callarchive/export/ -run TestExportCredentialHeaders -count=1 -v

const exportKey = "sk-export-header-key-0123456789"

func TestExportCredentialHeaders(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tn, err := store.CreateTenant(ctx, pool, "arch-x", "arch-x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AssignTenantScope(ctx, pool, tn.ID, "arch-x1", nil); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer srv.Close()
	level := callarchive.HeadersAll
	rec := record.New(record.Options{Pool: pool, Version: "test", Policy: func() record.Policy {
		return record.Policy{Record: true, Tenants: map[string]bool{tn.ID: true}, Pipelines: map[string]bool{"guard-verdict": true},
			MaxSensitivity: "credentials", MaxBytes: 1 << 30, PipelineShare: 1, Headers: level}
	}})
	record.Install(rec)
	t.Cleanup(func() { record.Install(nil) })
	ids := map[string]string{}
	// One row per level at sensitivity internal, and one at the level all
	// at sensitivity credentials: it counts under both.
	for _, l := range []string{callarchive.HeadersAll, callarchive.HeadersNoCredentials, callarchive.HeadersNone, "all+credentials"} {
		level = strings.TrimSuffix(l, "+credentials")
		c := callarchive.NewCall("guard-verdict")
		c.Scopes, c.Sensitivity = []string{"arch-x1"}, "internal"
		c.HomeScope, c.HomeTenant = "arch-x1", tn.ID // a caller's anchor: the prompt shows no block
		if l == "all+credentials" {
			c.Sensitivity = "credentials"
		}
		body := []byte(`{"messages":[]}`)
		req, err := http.NewRequestWithContext(callarchive.WithCall(ctx, c), http.MethodPost, srv.URL+"/v1/chat/completions", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+exportKey)
		resp, err := httpx.DoRetryOnce(http.DefaultClient, req, body, httpx.WireOpenAIChat)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if err := rec.Settle(sctx); err != nil {
			t.Fatal(err)
		}
		cancel()
		ids[l] = c.ID
	}
	// A row as a writer of 204 leaves it: response headers, no level.
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (pipeline, scopes, sensitivity, headers, stored_bytes)
	  VALUES ('guard-verdict', ARRAY['arch-x1'], 'internal', '{"Set-Cookie":["lb=1"]}'::jsonb, 0)`); err != nil {
		t.Fatal(err)
	}

	t.Run("without -include-credentials", func(t *testing.T) {
		var buf bytes.Buffer
		sum, err := export.Export(ctx, pool, &buf, export.Options{})
		if err != nil {
			t.Fatal(err)
		}
		_, rows, trailer, raw := readArchive(t, buf.Bytes())
		c := counts(t, trailer)
		if len(rows) != 2 || c.Rows != 2 || c.SkippedCredentialHeaders != 3 || c.SkippedCredentials != 1 || c.IncludedCredentialHeaders != 0 || c != sum.Counts {
			t.Fatalf("rows %d counts %+v summary %+v; want the no-credentials and the none row, 3 held back for their headers, 1 of them for its sensitivity too", len(rows), c, sum.Counts)
		}
		if bytes.Contains(raw, []byte(exportKey)) {
			t.Fatal("the backend key left the database without -include-credentials")
		}
		for _, row := range rows {
			var id string
			_ = json.Unmarshal(row["call_id"], &id)
			if id != ids[callarchive.HeadersNoCredentials] && id != ids[callarchive.HeadersNone] {
				t.Errorf("exported row %s is not one of the rows without a credential value", id)
			}
		}
	})

	t.Run("with -include-credentials", func(t *testing.T) {
		var buf bytes.Buffer
		sum, err := export.Export(ctx, pool, &buf, export.Options{IncludeCredentials: true})
		if err != nil {
			t.Fatal(err)
		}
		_, rows, trailer, raw := readArchive(t, buf.Bytes())
		c := counts(t, trailer)
		if len(rows) != 5 || c.Rows != 5 || c.IncludedCredentialHeaders != 3 || c.IncludedCredentials != 1 || c.SkippedCredentialHeaders != 0 || c != sum.Counts {
			t.Fatalf("rows %d counts %+v; want 5 rows, 3 with credential-carrying headers, 1 of them at credentials", len(rows), c)
		}
		if !bytes.Contains(raw, []byte(`"Bearer `+exportKey+`"`)) {
			t.Fatal("the file lacks the request header of the level-all row")
		}
	})

	t.Run("show", func(t *testing.T) {
		var out bytes.Buffer
		sum, err := export.Show(ctx, pool, &out, export.Options{IncludeCredentials: true}, export.ShowOptions{})
		if err != nil {
			t.Fatal(err)
		}
		s := out.String()
		if sum.Counts.Rows != 5 || strings.Contains(s, exportKey) || strings.Contains(s, "lb=1") {
			t.Fatalf("show without -content: rows %d, or a header value printed:\n%s", sum.Counts.Rows, s)
		}
		for _, part := range []string{
			"header_level=all", "Authorization:" + strconv.Itoa(len("Bearer "+exportKey)), "credential_headers=Authorization",
			"header_level=no-credentials", "Authorization:withheld", "headers_withheld=Authorization",
			"header_level=none", "header_level=-", "response_headers={Set-Cookie:4}",
			"sent=POST:/v1/chat/completions{Host:",
		} {
			if !strings.Contains(s, part) {
				t.Errorf("show misses %q:\n%s", part, s)
			}
		}
		out.Reset()
		if _, err := export.Show(ctx, pool, &out, export.Options{IncludeCredentials: true, CallID: ids[callarchive.HeadersAll]}, export.ShowOptions{Content: true}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "sent[1] Authorization: Bearer "+exportKey) {
			t.Errorf("show -content lacks the header value:\n%s", out.String())
		}
		out.Reset()
		if _, err := export.Show(ctx, pool, &out, export.Options{}, export.ShowOptions{Content: true}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), exportKey) || !strings.Contains(out.String(), "sent[1] Authorization: <withheld>") {
			t.Errorf("show -content without -include-credentials:\n%s", out.String())
		}
	})
}
