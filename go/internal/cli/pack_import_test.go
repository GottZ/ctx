// ctx pack import — the CLI half.
//
// The command is judged on three promises that the integration tests cannot
// see (they call the handler, not the CLI):
//
//   - the offline verify runs FIRST: a pack with a finding exits 1 and sends
//     no request at all (the server would refuse the window, but a client that
//     asks before it checks has already told the server the manifest);
//   - --dry-run prints the window count and writes nothing (one begin with
//     dry_run, no window, no finish);
//   - a full run prints ONE line per window and ends with the finish's
//     verdict, so an operator can see which window refused which block.
package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// runPackImport executes `ctx pack import` against c and returns stdout,
// stderr and the command error.
func runPackImport(t *testing.T, c *Client, args ...string) (string, string, error) {
	t.Helper()
	cmd := packImportCmd(func() (*Client, error) { return c, nil })
	var out, errOut strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

func TestPackImportDryRunSendsOneBegin(t *testing.T) {
	dir := writeFixturePack(t, nil)
	var (
		mu    sync.Mutex
		paths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"accepted":true,"dry_run":true,` +
			`"pack_uuid":"11111111-1111-4111-8111-111111111111","pack_name":"demo-pack","pack_version":1,` +
			`"manifest_sha256":"` + strings.Repeat("a", 64) + `","scope":"default:pack-demo","sensitivity":"internal",` +
			`"blocks":1,"window_size":100,"windows":1}`))
	}))
	defer srv.Close()

	c := NewClientWithTimeout(Config{BaseURL: srv.URL, Key: "fixture-key"}, 5*time.Second, maxResponseSize)
	out, errOut, err := runPackImport(t, c, dir, "--scope", "default:pack-demo", "--dry-run")
	if err != nil {
		t.Fatalf("dry run: %v (stderr %q)", err, errOut)
	}
	if !strings.Contains(out, "1 windows of 100") {
		t.Fatalf("stdout %q does not report the window count", out)
	}
	if !strings.Contains(out, "dry-run") {
		t.Fatalf("stdout %q does not say that nothing was written", out)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 1 || paths[0] != "/api/pack/import/begin" {
		t.Fatalf("dry run called %v, want exactly the begin route", paths)
	}
}

func TestPackImportRefusesInvalidPackBeforeAnyRequest(t *testing.T) {
	dir := writeFixturePack(t, func(dir string) {
		// Flip the manifest root: a finding the offline verifier sees and the
		// server would only see at begin.
		raw, err := os.ReadFile(dir + "/pack.json")
		if err != nil {
			t.Fatalf("read pack.json: %v", err)
		}
		var man map[string]any
		if err := json.Unmarshal(raw, &man); err != nil {
			t.Fatalf("decode pack.json: %v", err)
		}
		man["manifest_sha256"] = strings.Repeat("0", 64)
		out, err := json.Marshal(man)
		if err != nil {
			t.Fatalf("encode pack.json: %v", err)
		}
		if err := os.WriteFile(dir+"/pack.json", out, 0o644); err != nil {
			t.Fatalf("write pack.json: %v", err)
		}
	})
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := NewClientWithTimeout(Config{BaseURL: srv.URL, Key: "fixture-key"}, 5*time.Second, maxResponseSize)
	_, errOut, err := runPackImport(t, c, dir, "--scope", "default:pack-demo")
	if err == nil {
		t.Fatal("an invalid pack must fail the import")
	}
	if !strings.Contains(errOut, "manifest_hash_mismatch") {
		t.Fatalf("stderr %q does not carry the finding", errOut)
	}
	if called {
		t.Fatal("the CLI asked the server before it verified the pack")
	}
}

func TestPackImportPrintsOneLinePerWindow(t *testing.T) {
	dir := writeFixturePack(t, nil)
	var beginBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/pack/import/begin":
			_ = json.NewDecoder(r.Body).Decode(&beginBody)
			_, _ = w.Write([]byte(`{"success":true,"accepted":true,"dry_run":false,` +
				`"pack_uuid":"22222222-2222-4222-8222-222222222222","pack_name":"demo-pack","pack_version":1,` +
				`"manifest_sha256":"` + strings.Repeat("b", 64) + `","scope":"default:pack-demo","sensitivity":"internal",` +
				`"blocks":1,"window_size":1,"windows":1}`))
		case "/api/pack/import/window":
			_, _ = w.Write([]byte(`{"success":true,"pack_uuid":"22222222-2222-4222-8222-222222222222",` +
				`"window":0,"windows_done":1,"windows_total":1,` +
				`"results":[{"file":"blocks/0001-demo.md","action":"created"}]}`))
		case "/api/pack/import/finish":
			_, _ = w.Write([]byte(`{"success":true,"state":"complete","windows_done":1,"windows_total":1,` +
				`"blocks_present":1,"blocks_expected":1}`))
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	c := NewClientWithTimeout(Config{BaseURL: srv.URL, Key: "fixture-key"}, 5*time.Second, maxResponseSize)
	out, errOut, err := runPackImport(t, c, dir, "--scope", "default:pack-demo", "--sensitivity", "internal")
	if err != nil {
		t.Fatalf("import: %v (stderr %q)", err, errOut)
	}
	if !strings.Contains(out, "window 1/1: 1 blocks — 1 created, 0 updated, 0 unchanged") {
		t.Fatalf("stdout %q does not carry the window line", out)
	}
	if !strings.Contains(out, "finish: complete") {
		t.Fatalf("stdout %q does not carry the finish verdict", out)
	}
	// The begin body is the pack.json head itself plus the two values the
	// format does not carry: the server needs the head verbatim (its hash is
	// over the blocks array) and the operator's scope/sensitivity.
	if beginBody["scope"] != "default:pack-demo" || beginBody["sensitivity"] != "internal" {
		t.Fatalf("begin body = %v, want scope and sensitivity carried", beginBody)
	}
	if beginBody["name"] != "demo-pack" || beginBody["format"] != "ctx-pack/1" {
		t.Fatalf("begin body = %v, want the pack.json head", beginBody)
	}
}

func TestPackImportExitsNonZeroOnIncomplete(t *testing.T) {
	dir := writeFixturePack(t, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/pack/import/begin":
			_, _ = w.Write([]byte(`{"success":true,"accepted":true,"pack_uuid":"33333333-3333-4333-8333-333333333333",` +
				`"pack_name":"demo-pack","pack_version":1,"blocks":1,"window_size":1,"windows":1,"dry_run":false}`))
		case "/api/pack/import/window":
			_, _ = w.Write([]byte(`{"success":true,"window":0,"windows_done":1,"windows_total":1,` +
				`"results":[{"file":"blocks/0001-demo.md","action":"refused","reason":"identity_claimed_by_client"}]}`))
		case "/api/pack/import/finish":
			_, _ = w.Write([]byte(`{"success":true,"state":"incomplete","windows_done":1,"windows_total":1,` +
				`"blocks_present":0,"blocks_expected":1,"reason":"0 of 1 blocks of this pack version are in the store (1 were refused or never sent)"}`))
		}
	}))
	defer srv.Close()

	c := NewClientWithTimeout(Config{BaseURL: srv.URL, Key: "fixture-key"}, 5*time.Second, maxResponseSize)
	out, errOut, err := runPackImport(t, c, dir, "--scope", "default:pack-demo")
	if err == nil {
		t.Fatal("an incomplete import must not exit 0: the caller asked for the pack to be in the store")
	}
	if !strings.Contains(errOut, "refused: blocks/0001-demo.md (identity_claimed_by_client)") {
		t.Fatalf("stderr %q does not name the refused block and its reason", errOut)
	}
	if !strings.Contains(out, "finish: incomplete") {
		t.Fatalf("stdout %q does not carry the incomplete verdict", out)
	}
}

func TestPackImportAdminKeyHint(t *testing.T) {
	dir := writeFixturePack(t, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"success":false,"error":"admin key required"}`))
	}))
	defer srv.Close()

	c := NewClientWithTimeout(Config{BaseURL: srv.URL, Key: "fixture-key"}, 5*time.Second, maxResponseSize)
	_, errOut, err := runPackImport(t, c, dir, "--scope", "default:pack-demo", "--dry-run")
	if err == nil || !strings.Contains(err.Error(), "needs an admin or tenant-admin key") {
		t.Fatalf("err = %v (stderr %q), want the admin/tenant-admin hint on the 403", err, errOut)
	}
}
