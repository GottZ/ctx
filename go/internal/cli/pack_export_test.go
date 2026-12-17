// ctx pack export — the CLI half.
//
// Pinned here, against an httptest stand-in for the daemon:
//
//   - the 8-block fixture: 3 exportable, 5 refused one gate each (title-only
//     secret, bridge-key tenant block, grant-only block, …) ⇒ exactly 3 files,
//     5 refusal codes on stderr, exit 2, and the written pack passes
//     packfmt.Verify with 0 findings;
//   - the write is atomic: a 500 on page 2 leaves no <out>, no half pack and
//     no <out>.tmp-* behind; an orphan temp dir from an earlier crash is
//     reaped;
//   - --sensitivity internal is a usage error before any request;
//   - --dry-run writes nothing and prints the block list and page sizes;
//   - the CLI's detector is the server's detector (store.ApplyWriteDetector)
//     on the same fixture — one source, two callers.
package cli

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/store"
)

// packExportTestBlock is one wire row of POST /api/search (compact:false).
type packExportTestBlock struct {
	ID              string         `json:"id"`
	Category        string         `json:"category"`
	Title           string         `json:"title"`
	Content         string         `json:"content"`
	Tags            []string       `json:"tags"`
	Metadata        map[string]any `json:"metadata,omitempty"`
	Scope           string         `json:"scope"`
	Sensitivity     string         `json:"sensitivity"`
	TypeName        string         `json:"type"`
	Untrusted       bool           `json:"untrusted,omitempty"`
	UntrustedOrigin string         `json:"untrusted_origin,omitempty"`
}

// The secret shapes are GitHub PATs / AWS key ids (sensitivity.Scan rules).
const (
	packExportTitleSecret = "Rotate leaked ghp_abcdefghijklmnopqrstuvwxyz0123456789 now"
	packExportBodySecret  = "aws AKIAIOSFODNN7EXAMPLE in the text"
	packExportTenant      = "acme"
	packExportScope       = "acme:main"
)

// packExport8Blocks is the fixture the tests use: 3 exportable and 5
// refused, each at exactly ONE gate.
func packExport8Blocks() []packExportTestBlock {
	clean := func(id, cat, title string, tags []string) packExportTestBlock {
		return packExportTestBlock{
			ID: id, Category: cat, Title: title, Content: "plain runbook text\n",
			Tags: tags, Scope: packExportScope, Sensitivity: "public", TypeName: "knowledge",
		}
	}
	return []packExportTestBlock{
		clean("b1", "infrastructure", "Proxmox Host neu starten", []string{"proxmox", "reboot"}),
		clean("b2", "infrastructure", "Ceph OSD ersetzen", []string{"ceph"}),
		clean("b3", "learnings", "Backup restore drill", nil),
		// Gate 1: not_public.
		func() packExportTestBlock {
			b := clean("g1", "infrastructure", "Internal budget plan", nil)
			b.Sensitivity = "internal"
			return b
		}(),
		// Gate 2: detector_hit — the secret is ONLY in the title, content clean.
		func() packExportTestBlock {
			b := clean("g2", "infrastructure", packExportTitleSecret, nil)
			return b
		}(),
		// Gate 3: untrusted_origin.
		func() packExportTestBlock {
			b := clean("g3", "learnings", "Agent session digest", nil)
			b.UntrustedOrigin = "session-digest"
			return b
		}(),
		// Gate 6: cross_tenant — the bridge key reads a foreign tenant's scope.
		func() packExportTestBlock {
			b := clean("r4", "infrastructure", "Globex runbook", nil)
			b.Scope = "globex:main"
			return b
		}(),
		// Gate 7: grant_only — reachable through a block grant, scope not in
		// whoami.read_scopes.
		func() packExportTestBlock {
			b := clean("r5", "infrastructure", "Shared by block grant", nil)
			b.Scope = "acme:shared"
			return b
		}(),
	}
}

// packExportWhoami is the bridge key's identity: home scope acme:main, read
// scopes include the foreign tenant scope via a scope grant, not acme:shared.
func packExportTestWhoami() map[string]any {
	return map[string]any{
		"success":     true,
		"label":       "fixture-key",
		"home_scope":  packExportScope,
		"read_scopes": []string{packExportScope, "globex:main"},
		"tenant_slug": packExportTenant,
		"tenant_id":   "11111111-1111-4111-8111-111111111111",
	}
}

// packExportServer serves GET /api/whoami and paged POST /api/search. pages is
// indexed by request number (0-based); the last page repeats if more requests
// arrive. onPage, when set, runs inside the handler for that page (used to
// inspect the on-disk temp dir mid-export).
type packExportServer struct {
	mu       sync.Mutex
	requests []map[string]any // decoded search bodies in order
	paths    []string
	whoami   int // whoami calls
}

func newPackExportServer(t *testing.T, pages [][]packExportTestBlock, onPage func(page int)) (*packExportServer, *httptest.Server) {
	t.Helper()
	st := &packExportServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		st.paths = append(st.paths, r.Method+" "+r.URL.Path)
		st.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/whoami":
			st.mu.Lock()
			st.whoami++
			st.mu.Unlock()
			raw, _ := json.Marshal(packExportTestWhoami())
			_, _ = w.Write(raw)
		case "/api/search":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			st.mu.Lock()
			idx := len(st.requests)
			st.requests = append(st.requests, body)
			st.mu.Unlock()
			if onPage != nil && idx == 1 {
				onPage(idx)
			}
			pageIdx := idx
			if pageIdx >= len(pages) {
				pageIdx = len(pages) - 1
			}
			resp := map[string]any{
				"success": true,
				"count":   len(pages[pageIdx]),
				"compact": false,
				"filters": map[string]any{"sensitivity": "public"},
				"results": pages[pageIdx],
			}
			if pageIdx < len(pages)-1 {
				resp["next_after"] = map[string]any{
					"after_updated": "2026-12-11T09:00:00Z",
					"after_id":      "22222222-2222-4222-8222-222222222222",
				}
			} else {
				resp["next_after"] = nil
			}
			raw, _ := json.Marshal(resp)
			_, _ = w.Write(raw)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return st, srv
}

// runPackExport executes the export command against c (a fake-client wrapper)
// and returns stdout, stderr and the command error.
func runPackExport(t *testing.T, c *Client, args ...string) (string, string, error) {
	t.Helper()
	cmd := packExportCmd(func() (*Client, error) { return c, nil })
	var out, errOut strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

func packExportClient(srv *httptest.Server) *Client {
	return NewClientWithTimeout(Config{BaseURL: srv.URL, Key: "fixture-key"}, 5*time.Second, maxResponseSize)
}

func packExportExitCode(t *testing.T, err error) int {
	t.Helper()
	var ece *ExitCodeError
	if !errors.As(err, &ece) {
		t.Fatalf("want *ExitCodeError, got %T: %v", err, err)
	}
	return ece.Code
}

// packExportTmpEntries lists any <out>.tmp-* leftovers in out's parent dir.
func packExportTmpEntries(t *testing.T, out string) []string {
	t.Helper()
	parent := filepath.Dir(out)
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatalf("read parent %s: %v", parent, err)
	}
	prefix := filepath.Base(out) + ".tmp-"
	var found []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			found = append(found, e.Name())
		}
	}
	return found
}

// TestPackExport8BlockFixture is the regression test: 8 blocks in, 3 out,
// 5 refusals with the right code each, exit 2, and the written pack is valid.
func TestPackExport8BlockFixture(t *testing.T) {
	all := packExport8Blocks()
	st, srv := newPackExportServer(t, [][]packExportTestBlock{all[:5], all[5:]}, func(page int) {
		// Mid-export (page 2 request): the temp dir exists with 0700 and the
		// block files written so far are 0644 — the atomicity contract seen
		// from the filesystem while the pack is still incomplete.
		parent := filepath.Dir(outPathFor(t))
		entries, err := os.ReadDir(parent)
		if err != nil {
			t.Errorf("mid-export read parent: %v", err)
			return
		}
		prefix := filepath.Base(outPathFor(t)) + ".tmp-"
		found := false
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), prefix) {
				continue
			}
			found = true
			info, err := e.Info()
			if err != nil {
				t.Errorf("mid-export stat temp dir: %v", err)
			} else if info.Mode().Perm() != 0o700 {
				t.Errorf("temp dir mode = %o, want 700", info.Mode().Perm())
			}
			blockDir := filepath.Join(parent, e.Name(), "blocks")
			files, err := os.ReadDir(blockDir)
			if err != nil {
				t.Errorf("mid-export read blocks: %v", err)
				continue
			}
			for _, f := range files {
				fi, err := f.Info()
				if err != nil {
					t.Errorf("mid-export stat block: %v", err)
				} else if fi.Mode().Perm() != 0o644 {
					t.Errorf("block file mode = %o, want 644", fi.Mode().Perm())
				}
			}
		}
		if !found {
			t.Error("mid-export: no <out>.tmp-* directory on disk")
		}
	})
	_ = st
	c := packExportClient(srv)

	parent := t.TempDir()
	out := filepath.Join(parent, "fixture-pack")
	// An orphan temp dir from an earlier crash must be reaped at start.
	orphan := filepath.Join(parent, "fixture-pack.tmp-999999")
	if err := os.MkdirAll(orphan, 0o700); err != nil {
		t.Fatal(err)
	}

	packExportOutPath = out
	defer func() { packExportOutPath = "" }()

	stdout, stderr, err := runPackExport(t, c, "--name", "fixture-pack", "--scope", packExportScope, "--out", out)
	if err == nil {
		t.Fatal("want exit 2 on refusals, got nil")
	}
	if code := packExportExitCode(t, err); code != 2 {
		t.Fatalf("exit code = %d, want 2 (refusals) — err=%v stderr=%q", code, err, stderr)
	}

	// Exactly 3 block files and pack.json.
	blockFiles, err := filepath.Glob(filepath.Join(out, "blocks", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(blockFiles) != 3 {
		t.Fatalf("block files = %d (%v), want 3", len(blockFiles), blockFiles)
	}
	for _, f := range blockFiles {
		fi, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o644 {
			t.Errorf("%s mode = %o, want 644", f, fi.Mode().Perm())
		}
	}
	for _, dir := range []string{out, filepath.Join(out, "blocks")} {
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o755 {
			t.Errorf("%s mode = %o, want 755", dir, fi.Mode().Perm())
		}
	}

	// The 5 refusal codes, each exactly once, and the pack verifies clean.
	for _, code := range []string{"not_public", "detector_hit", "untrusted_origin", "cross_tenant", "grant_only"} {
		if n := strings.Count(stderr, "("+code+")"); n != 1 {
			t.Errorf("stderr carries %q %d times, want 1; stderr:\n%s", code, n, stderr)
		}
	}
	if strings.Contains(stderr, "derived_block") || strings.Contains(stderr, "issue_domain") {
		t.Errorf("unexpected gate code in stderr:\n%s", stderr)
	}
	if !strings.Contains(stdout, "3 blocks") || !strings.Contains(stdout, "5 refused") {
		t.Errorf("stdout does not report 3 blocks / 5 refused: %q", stdout)
	}

	rep, err := packfmt.Verify(os.DirFS(out))
	if err != nil {
		t.Fatalf("packfmt.Verify: %v", err)
	}
	if !rep.OK() {
		t.Fatalf("written pack has findings: %v", rep.Findings)
	}
	if rep.Blocks != 3 || rep.Name != "fixture-pack" || rep.Version != 1 {
		t.Fatalf("verify report = %+v, want fixture-pack v1 with 3 blocks", rep)
	}

	// The orphan was reaped, none of our own temp dirs remain.
	if left := packExportTmpEntries(t, out); len(left) != 0 {
		t.Fatalf("temp leftovers after export: %v", left)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan temp dir survived the export: err=%v", err)
	}

	// The provider got 2 pages: 50 per page, compact:false, sensitivity public,
	// and a cursor on page 2 only.
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.requests) != 2 {
		t.Fatalf("search requests = %d, want 2", len(st.requests))
	}
	for i, req := range st.requests {
		if req["compact"] != false {
			t.Errorf("page %d compact = %v, want false", i+1, req["compact"])
		}
		if req["limit"] != float64(50) {
			t.Errorf("page %d limit = %v, want 50", i+1, req["limit"])
		}
		if req["sensitivity"] != "public" {
			t.Errorf("page %d sensitivity = %v, want public", i+1, req["sensitivity"])
		}
	}
	if _, has := st.requests[0]["after"]; has {
		t.Error("page 1 carried an after cursor")
	}
	if _, has := st.requests[1]["after"]; !has {
		t.Error("page 2 carried no after cursor")
	}
}

// packExportOutPath is read by the mid-export callback (the fake server runs
// on another goroutine, so the test sets it before starting the command).
var packExportOutPath string

func outPathFor(t *testing.T) string {
	t.Helper()
	if packExportOutPath == "" {
		t.Fatal("packExportOutPath not set")
	}
	return packExportOutPath
}

// TestPackExportAbortMidwayLeavesNoPack: a 500 on page 2 must leave no <out>,
// no half pack and no temp dir — the atomicity promise on the failure path.
func TestPackExportAbortMidwayLeavesNoPack(t *testing.T) {
	all := packExport8Blocks()[:2]
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/whoami":
			raw, _ := json.Marshal(packExportTestWhoami())
			_, _ = w.Write(raw)
		case "/api/search":
			calls++
			if calls == 1 {
				raw, _ := json.Marshal(map[string]any{
					"success": true, "count": len(all), "compact": false,
					"filters":    map[string]any{"sensitivity": "public"},
					"results":    all,
					"next_after": map[string]any{"after_updated": "2026-12-11T09:00:00Z", "after_id": "22222222-2222-4222-8222-222222222222"},
				})
				_, _ = w.Write(raw)
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"success":false,"error":"boom"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	parent := t.TempDir()
	out := filepath.Join(parent, "aborted")
	_, stderr, err := runPackExport(t, packExportClient(srv), "--name", "aborted-pack", "--scope", packExportScope, "--out", out)
	if err == nil {
		t.Fatal("want an error on the page-2 500, got nil")
	}
	if code := packExportExitCode(t, err); code != 1 {
		t.Fatalf("exit code = %d, want 1 (environment error) — err=%v stderr=%q", code, err, stderr)
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error %q does not carry the server reason", err.Error())
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Fatalf("<out> exists after the abort: stat err=%v", statErr)
	}
	entries, readErr := os.ReadDir(parent)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("parent dir after abort holds %v, want nothing (temp reaped)", names)
	}
}

// TestPackExportDryRunWritesNothing: dry-run prints the block list, the
// refusals and the expected answer size per page, writes no file and still
// exits 2 when something was refused.
func TestPackExportDryRunWritesNothing(t *testing.T) {
	blocks := []packExportTestBlock{
		packExport8Blocks()[0],
		packExport8Blocks()[3], // internal → not_public
	}
	_, srv := newPackExportServer(t, [][]packExportTestBlock{blocks}, nil)
	parent := t.TempDir()
	out := filepath.Join(parent, "dry-out")

	stdout, stderr, err := runPackExport(t, packExportClient(srv),
		"--name", "dry-pack", "--scope", packExportScope, "--out", out, "--dry-run")
	if err == nil {
		t.Fatal("want exit 2 on the refused block, got nil")
	}
	if code := packExportExitCode(t, err); code != 2 {
		t.Fatalf("exit code = %d, want 2 — err=%v", code, err)
	}
	if !strings.Contains(stderr, "(not_public)") {
		t.Errorf("stderr %q does not name not_public", stderr)
	}
	if !strings.Contains(stdout, "block:") {
		t.Errorf("stdout %q does not list the exportable block", stdout)
	}
	if !strings.Contains(stdout, "bytes") {
		t.Errorf("stdout %q does not report the expected answer size per page", stdout)
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Fatalf("dry-run created %s", out)
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 0 {
		t.Fatalf("dry-run left %d entries in %s", len(entries), parent)
	}
}

// TestPackExportSensitivityInternalIsUsageError: nothing above public is a
// valid ceiling — a usage error, refused before the first request.
func TestPackExportSensitivityInternalIsUsageError(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "never")
	_, _, err := runPackExport(t, packExportClient(srv),
		"--name", "sens-pack", "--scope", packExportScope, "--out", out, "--sensitivity", "internal")
	if err == nil {
		t.Fatal("--sensitivity internal must be a usage error")
	}
	if code := packExportExitCode(t, err); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.Contains(err.Error(), "sensitivity") {
		t.Fatalf("error %q does not mention sensitivity", err.Error())
	}
	if calls != 0 {
		t.Fatalf("the CLI sent %d request(s) despite the usage error", calls)
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Fatalf("usage error created %s", out)
	}
}

// TestPackExportGateTable pins all seven gates individually and
// in order: each block below fails exactly one gate (the comment names it) and
// the clean block passes all seven.
func TestPackExportGateTable(t *testing.T) {
	keyTenant := packExportTenant
	readScopes := map[string]bool{packExportScope: true, "globex:main": true}
	clean := func() packExportBlock {
		return packExportBlock{
			Category: "infrastructure", Title: "Clean runbook", Content: "plain text",
			Tags: []string{"ops"}, Scope: packExportScope, Sensitivity: "public", TypeName: "knowledge",
		}
	}
	cases := []struct {
		name string
		want string
		mut  func(*packExportBlock)
	}{
		{"clean_passes", "", func(b *packExportBlock) {}},
		{"level_internal", "not_public", func(b *packExportBlock) { b.Sensitivity = "internal" }},
		{"level_empty_is_fail_closed", "not_public", func(b *packExportBlock) { b.Sensitivity = "" }},
		{"detector_content", "detector_hit", func(b *packExportBlock) { b.Content = packExportBodySecret }},
		{"detector_title_only", "detector_hit", func(b *packExportBlock) { b.Title = packExportTitleSecret }},
		{"detector_tag_only", "detector_hit", func(b *packExportBlock) { b.Tags = []string{"ghp_abcdefghijklmnopqrstuvwxyz0123456789"} }},
		{"detector_category_only", "detector_hit", func(b *packExportBlock) { b.Category = "ghp_abcdefghijklmnopqrstuvwxyz0123456789" }},
		{"untrusted_origin_set", "untrusted_origin", func(b *packExportBlock) { b.UntrustedOrigin = "session-digest" }},
		{"untrusted_type", "untrusted_origin", func(b *packExportBlock) { b.TypeName = "untrusted" }},
		// An imported foreign block must never leave again under this instance's
		// name: the pack type OR the server-owned mark refuses it, independently —
		// the `untrusted` flag of the search answer is absent when the registry is nil.
		{"pack_type_without_flag", "untrusted_origin", func(b *packExportBlock) { b.TypeName = "pack" }},
		{"pack_mark_on_other_type", "untrusted_origin", func(b *packExportBlock) {
			b.Metadata = map[string]any{"pack_name": "foreign-pack"}
		}},
		{"derived_type_insight", "derived_block", func(b *packExportBlock) { b.TypeName = "insight" }},
		{"derived_type_catalog", "derived_block", func(b *packExportBlock) { b.TypeName = "catalog" }},
		{"derived_metadata_provenance", "derived_block", func(b *packExportBlock) {
			b.Metadata = map[string]any{"provenance": map[string]any{"arm": "x"}}
		}},
		{"issue_domain_issue", "issue_domain", func(b *packExportBlock) { b.TypeName = "issue" }},
		{"issue_domain_comment", "issue_domain", func(b *packExportBlock) { b.TypeName = "comment" }},
		{"cross_tenant", "cross_tenant", func(b *packExportBlock) { b.Scope = "globex:main" }},
		{"grant_only", "grant_only", func(b *packExportBlock) { b.Scope = "acme:shared" }},
		// Order: a block failing several gates reports the FIRST gate only.
		{"order_level_before_detector", "not_public", func(b *packExportBlock) {
			b.Sensitivity = "internal"
			b.Content = packExportBodySecret
		}},
		{"order_detector_before_untrusted", "detector_hit", func(b *packExportBlock) {
			b.Content = packExportBodySecret
			b.UntrustedOrigin = "x"
		}},
		{"order_tenant_before_grant_only", "cross_tenant", func(b *packExportBlock) { b.Scope = "other:main" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := clean()
			c.mut(&b)
			code, _ := packExportGate(b, keyTenant, readScopes)
			if code != c.want {
				t.Fatalf("gate code = %q, want %q", code, c.want)
			}
		})
	}
}

// TestPackExportRefusesMissingSensitivityEcho: the server must echo
// the applied sensitivity ceiling in `filters.sensitivity`; a page without
// that echo could come from a server that never applied the filter (and would
// leak internal blocks), so the export aborts with exit 1 and writes no pack.
func TestPackExportRefusesMissingSensitivityEcho(t *testing.T) {
	blocks := packExport8Blocks()[:1]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/whoami":
			raw, _ := json.Marshal(packExportTestWhoami())
			_, _ = w.Write(raw)
		case "/api/search":
			// No `filters` object: an old server that ignores `sensitivity`.
			raw, _ := json.Marshal(map[string]any{
				"success": true, "count": len(blocks), "compact": false,
				"results": blocks, "next_after": nil,
			})
			_, _ = w.Write(raw)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	parent := t.TempDir()
	out := filepath.Join(parent, "no-echo-pack")
	_, stderr, err := runPackExport(t, packExportClient(srv),
		"--name", "no-echo-pack", "--scope", packExportScope, "--out", out)
	if err == nil {
		t.Fatal("export must exit 1 when the server does not echo the applied sensitivity ceiling")
	}
	if code := packExportExitCode(t, err); code != 1 {
		t.Fatalf("exit code = %d, want 1 (fail-closed) — err=%v stderr=%q", code, err, stderr)
	}
	if !strings.Contains(err.Error(), "filters.sensitivity") && !strings.Contains(err.Error(), "sensitivity ceiling") {
		t.Fatalf("error %q does not name the missing sensitivity ceiling echo", err.Error())
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Fatalf("<out> exists after the missing echo: stat err=%v", statErr)
	}
	if left := packExportTmpEntries(t, out); len(left) != 0 {
		t.Fatalf("temp leftovers after missing echo: %v", left)
	}
}

func TestPackExportRefusesWrongSensitivityEcho(t *testing.T) {
	blocks := packExport8Blocks()[:1]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/whoami":
			raw, _ := json.Marshal(packExportTestWhoami())
			_, _ = w.Write(raw)
		case "/api/search":
			raw, _ := json.Marshal(map[string]any{
				"success": true, "count": len(blocks), "compact": false,
				"filters":    map[string]any{"sensitivity": "internal"},
				"results":    blocks,
				"next_after": nil,
			})
			_, _ = w.Write(raw)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "wrong-echo-pack")
	_, stderr, err := runPackExport(t, packExportClient(srv),
		"--name", "wrong-echo-pack", "--scope", packExportScope, "--out", out)
	if err == nil {
		t.Fatal("export must exit 1 when the echoed sensitivity ceiling is not public")
	}
	if code := packExportExitCode(t, err); code != 1 {
		t.Fatalf("exit code = %d, want 1 — err=%v stderr=%q", code, err, stderr)
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Fatalf("<out> exists after the wrong echo: stat err=%v", statErr)
	}
}

// TestPackExportDetectorParity runs the server's write detector
// (store.ApplyWriteDetector → sensitivity.Scan) and the CLI's export gate
// (sensitivity.ScanBlock over content+title+tags+category) over the same
// fixtures: same hit, same kind. The title-only probe documents the deliberate
// difference: the export gate scans more fields, the detector itself is one.
func TestPackExportDetectorParity(t *testing.T) {
	fixtures := []struct {
		name, content string
		wantHit       bool
		wantKind      string
	}{
		{"aws_key", packExportBodySecret, true, "aws-key"},
		{"github_token", "token ghp_abcdefghijklmnopqrstuvwxyz0123456789", true, "token-prefix"},
		{"clean_prose", "Restart the host and check the service status.", false, ""},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			// Server path (the ONE store implementation the handler delegates to).
			_, _, srvMatch := store.ApplyWriteDetector(f.content, store.SensitivityWrite{}, map[string]any{})
			serverHit := srvMatch != nil
			if serverHit != f.wantHit {
				t.Fatalf("server detector hit = %v, want %v (match=%v)", serverHit, f.wantHit, srvMatch)
			}
			// CLI path: the export gate over a block carrying the same content.
			b := packExportBlock{
				Category: "infrastructure", Title: "clean title", Content: f.content,
				Scope: packExportScope, Sensitivity: "public", TypeName: "knowledge",
			}
			code, detail := packExportGate(b, packExportTenant, map[string]bool{packExportScope: true})
			cliHit := code == "detector_hit"
			if cliHit != f.wantHit {
				t.Fatalf("CLI export gate hit = %v (code %q detail %q), want %v", cliHit, code, detail, f.wantHit)
			}
			if f.wantHit {
				if srvMatch.Kind != f.wantKind {
					t.Fatalf("server kind = %q, want %q", srvMatch.Kind, f.wantKind)
				}
				if !strings.Contains(detail, f.wantKind) {
					t.Fatalf("CLI detail %q does not name the server kind %q", detail, f.wantKind)
				}
			}
		})
	}

	// Deliberate extra field coverage: a secret ONLY in the title is caught by
	// the export gate even though the content-only server path sees nothing.
	t.Run("title_only_secret_extra_coverage", func(t *testing.T) {
		content := "clean prose without a secret"
		if _, _, m := store.ApplyWriteDetector(content, store.SensitivityWrite{}, map[string]any{}); m != nil {
			t.Fatalf("content-only detector fired on clean prose: %v", m)
		}
		b := packExportBlock{
			Category: "infrastructure", Title: packExportTitleSecret, Content: content,
			Scope: packExportScope, Sensitivity: "public", TypeName: "knowledge",
		}
		if code, _ := packExportGate(b, packExportTenant, map[string]bool{packExportScope: true}); code != "detector_hit" {
			t.Fatalf("title-only secret: gate code = %q, want detector_hit", code)
		}
	})
}

// TestPackExportRoundTripContent: frontmatter and content survive byte-exact
// (title with spaces/quotes, tags, type), and the pack verifies clean.
func TestPackExportRoundTripContent(t *testing.T) {
	blocks := []packExportTestBlock{
		{
			ID: "b1", Category: "infrastructure", Title: `Proxmox "Host" neu starten`,
			Content: "line one\n---\nline three\n", Tags: []string{"proxmox", "reboot"},
			Scope: packExportScope, Sensitivity: "public", TypeName: "knowledge",
		},
	}
	_, srv := newPackExportServer(t, [][]packExportTestBlock{blocks}, nil)
	parent := t.TempDir()
	out := filepath.Join(parent, "roundtrip")
	stdout, stderr, err := runPackExport(t, packExportClient(srv),
		"--name", "roundtrip-pack", "--scope", packExportScope, "--out", out)
	if err != nil {
		t.Fatalf("export: %v (stdout %q stderr %q)", err, stdout, stderr)
	}
	files, err := filepath.Glob(filepath.Join(out, "blocks", "*.md"))
	if err != nil || len(files) != 1 {
		t.Fatalf("block files = %v (err %v), want 1", files, err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	fm, content, err := packfmt.ParseFrontmatter(raw)
	if err != nil {
		t.Fatalf("ParseFrontmatter: %v", err)
	}
	if fm.Category != "infrastructure" || fm.Title != `Proxmox "Host" neu starten` ||
		fm.Type != "knowledge" || strings.Join(fm.Tags, ",") != "proxmox,reboot" {
		t.Fatalf("frontmatter round-trip = %+v", fm)
	}
	if string(content) != blocks[0].Content {
		t.Fatalf("content round-trip changed:\n got: %q\nwant: %q", string(content), blocks[0].Content)
	}
	rep, err := packfmt.Verify(os.DirFS(out))
	if err != nil || !rep.OK() {
		t.Fatalf("packfmt.Verify err=%v findings=%v", err, rep.Findings)
	}
	if _, err := fs.Stat(os.DirFS(out), "pack.json"); err != nil {
		t.Fatalf("pack.json missing: %v", err)
	}
}

// packExportIDForTitle exports the given blocks as the named pack and returns
// each written block's frontmatter id keyed by block title.
func packExportIDForTitle(t *testing.T, packName string, blocks []packExportTestBlock) map[string]string {
	t.Helper()
	_, srv := newPackExportServer(t, [][]packExportTestBlock{blocks}, nil)
	out := filepath.Join(t.TempDir(), packName)
	stdout, stderr, err := runPackExport(t, packExportClient(srv),
		"--name", packName, "--scope", packExportScope, "--out", out)
	if err != nil {
		t.Fatalf("export %s: %v (stdout %q stderr %q)", packName, err, stdout, stderr)
	}
	files, err := filepath.Glob(filepath.Join(out, "blocks", "*.md"))
	if err != nil || len(files) != len(blocks) {
		t.Fatalf("export %s: block files = %v (err %v), want %d", packName, files, err, len(blocks))
	}
	ids := make(map[string]string, len(files))
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		fm, _, err := packfmt.ParseFrontmatter(raw)
		if err != nil {
			t.Fatalf("%s: ParseFrontmatter: %v", f, err)
		}
		ids[fm.Title] = fm.ID
	}
	return ids
}

// TestPackExportIDStableAcrossTitleAndPackName: the pack-local id is
// derived from the source block id (UUID), not from title/category — so a
// retitled block keeps its id across exports (updated, not created+archived) —
// and the pack name salts the derivation (another pack ⇒ another id). The id
// must satisfy the format's id grammar.
func TestPackExportIDStableAcrossTitleAndPackName(t *testing.T) {
	source := packExportTestBlock{
		ID: "0192f3c4-5d6e-7f80-9a1b-2c3d4e5f6071", Category: "infrastructure",
		Title: "Original runbook title", Content: "plain runbook text\n",
		Scope: packExportScope, Sensitivity: "public", TypeName: "knowledge",
	}
	renamed := source
	renamed.Title = "Completely different title"
	renamed.Category = "operations"

	first := packExportIDForTitle(t, "alpha-pack", []packExportTestBlock{source})
	second := packExportIDForTitle(t, "alpha-pack", []packExportTestBlock{renamed})
	otherPack := packExportIDForTitle(t, "beta-pack", []packExportTestBlock{source})

	idOriginal := first[source.Title]
	idRenamed := second[renamed.Title]
	idOther := otherPack[source.Title]
	if idOriginal == "" || idRenamed == "" || idOther == "" {
		t.Fatalf("missing derived ids: original=%q renamed=%q other=%q", idOriginal, idRenamed, idOther)
	}
	if idOriginal != idRenamed {
		t.Fatalf("retitled block got id %q, want the original id %q (title must not affect the id)", idRenamed, idOriginal)
	}
	if idOriginal == idOther {
		t.Fatalf("same block in another pack kept id %q — the pack name must salt the derivation", idOther)
	}
	idRe := regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	for _, id := range []string{idOriginal, idOther} {
		if !idRe.MatchString(id) {
			t.Errorf("derived id %q violates the format grammar %s", id, idRe)
		}
		if len(id) != 21 || id[0] != 'b' {
			t.Errorf("derived id %q = %d chars, want prefix b + 20 hex chars", id, len(id))
		}
		if !regexp.MustCompile(`^b[0-9a-f]{20}$`).MatchString(id) {
			t.Errorf("derived id %q is not b + 20 lowercase hex chars", id)
		}
	}
}

// TestPackExportIDCollisionExits1 pins the collision path: two source blocks
// mapping to the same derived id abort the export with exit 1 and a clear
// message — no suffix guessing, no half pack left behind.
func TestPackExportIDCollisionExits1(t *testing.T) {
	oldHash := packExportIDHash
	packExportIDHash = func(string, string) string { return "b" + strings.Repeat("a", 20) }
	defer func() { packExportIDHash = oldHash }()

	blocks := packExport8Blocks()[:2]
	_, srv := newPackExportServer(t, [][]packExportTestBlock{blocks}, nil)
	parent := t.TempDir()
	out := filepath.Join(parent, "collision-pack")
	stdout, stderr, err := runPackExport(t, packExportClient(srv),
		"--name", "collision-pack", "--scope", packExportScope, "--out", out)
	if err == nil {
		t.Fatal("export must fail on a pack id collision, got nil")
	}
	if code := packExportExitCode(t, err); code != 1 {
		t.Fatalf("exit code = %d, want 1 on collision — err=%v stdout=%q stderr=%q", code, err, stdout, stderr)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "collision") {
		t.Fatalf("error %q does not name the pack id collision", err.Error())
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Fatalf("<out> exists after a collision abort: stat err=%v", statErr)
	}
	if left := packExportTmpEntries(t, out); len(left) != 0 {
		t.Fatalf("temp leftovers after collision abort: %v", left)
	}
}
