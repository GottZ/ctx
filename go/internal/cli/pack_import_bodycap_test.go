// Body-cap regression: a valid 100-block pack of 50 KB '<'
// blocks was sent as ~30 MB because json.Marshal HTML-escapes '<' as \u003c,
// over the server's 10 MiB route cap. The CLI must encode without HTML
// escaping and cut windows by encoded bytes so no request exceeds the cap.
package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/packfmt"
)

// writeLargeFixturePack writes a valid pack of n blocks whose content is
// repeat(byte, 51200) — exactly MaxBlockBytes — and returns its directory.
func writeLargeFixturePack(t *testing.T, n int, fill byte) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "blocks"), 0o755); err != nil {
		t.Fatal(err)
	}
	var entries []packfmt.ManifestEntry
	for i := 1; i <= n; i++ {
		id := fmt.Sprintf("b%04d", i)
		file := fmt.Sprintf("blocks/%04d-%s.md", i, id)
		body := "---\nid: " + id + "\ncategory: reference\ntitle: Block " + id + "\n---\n" + strings.Repeat(string([]byte{fill}), packfmt.MaxBlockBytes)
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(body))
		entries = append(entries, packfmt.ManifestEntry{File: file, SHA256: hex.EncodeToString(sum[:])})
	}
	h, err := packfmt.ManifestHash(entries)
	if err != nil {
		t.Fatal(err)
	}
	man := packfmt.Manifest{
		Format:         packfmt.FormatV1,
		Name:           "demo-pack",
		Version:        1,
		Title:          "Demo",
		License:        "proprietary",
		GeneratedBy:    "ctx test",
		GeneratedAt:    "2026-12-11T16:00:00Z",
		ManifestSHA256: h,
		Blocks:         entries,
	}
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pack.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPackImportNeverSendsWindowOverBodyCap(t *testing.T) {
	const n = 100
	dir := writeLargeFixturePack(t, n, '<')

	var (
		maxBody    int
		windowBody []byte
		windowReqs int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/pack/import/begin":
			_, _ = w.Write([]byte(`{"success":true,"accepted":true,"dry_run":false,` +
				`"pack_uuid":"44444444-4444-4444-8444-444444444444","pack_name":"demo-pack","pack_version":1,` +
				`"manifest_sha256":"` + strings.Repeat("a", 64) + `","scope":"default:pack-demo","sensitivity":"internal",` +
				`"blocks":100,"window_size":100,"windows":1}`))
		case "/api/pack/import/window":
			windowReqs++
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read window body: %v", err)
			}
			if len(data) > maxBody {
				maxBody = len(data)
			}
			if windowReqs == 1 {
				windowBody = data
			}
			results := make([]map[string]string, 0, n)
			for i := 1; i <= n; i++ {
				results = append(results, map[string]string{
					"file":   fmt.Sprintf("blocks/%04d-b%04d.md", i, i),
					"action": "created",
				})
			}
			raw, _ := json.Marshal(map[string]any{
				"success": true, "pack_uuid": "44444444-4444-4444-8444-444444444444",
				"window": 0, "windows_done": 1, "windows_total": 1, "results": results,
			})
			_, _ = w.Write(raw)
		case "/api/pack/import/finish":
			_, _ = w.Write([]byte(`{"success":true,"state":"complete","windows_done":1,"windows_total":1,` +
				`"blocks_present":100,"blocks_expected":100}`))
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	c := NewClientWithTimeout(Config{BaseURL: srv.URL, Key: "fixture-key"}, 10*time.Second, maxResponseSize)
	out, errOut, err := runPackImport(t, c, dir, "--scope", "default:pack-demo")
	if err != nil {
		t.Fatalf("import: %v (stdout %q stderr %q)", err, out, errOut)
	}
	if windowReqs != 1 {
		t.Fatalf("window requests = %d, want 1", windowReqs)
	}
	if maxBody > packfmt.MaxImportBodyBytes {
		t.Fatalf("largest window request = %d bytes, over the server cap %d", maxBody, packfmt.MaxImportBodyBytes)
	}
	if !bytes.Contains(windowBody, []byte("<")) || bytes.Contains(windowBody, []byte(`\u003c`)) {
		t.Fatalf("window body HTML-escaped '<' (len=%d, rawLT=%v)", len(windowBody),
			bytes.Contains(windowBody, []byte("<")))
	}
}

// Probe: 100 blocks of 51200 bytes filled with 0x01 encode to six
// bytes per byte (\u0001) even with HTML escaping off, so the pack needs THREE
// byte-bounded windows. The CLI plans them BEFORE the real begin (the probe
// begin with dry_run answers window_size), sends windows=3, and the import
// completes against a fake server that validates the plan the way the real
// server does.
func TestPackImportPlansByteWindowsBeforeBegin(t *testing.T) {
	const n = 100
	dir := writeLargeFixturePack(t, n, 0x01)

	var (
		mu           sync.Mutex
		beginCalls   int
		sentWindows  []int
		windowReqs   int
		windowBodies [][]byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/pack/import/begin":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode begin body: %v", err)
			}
			mu.Lock()
			beginCalls++
			mu.Unlock()
			dry, _ := body["dry_run"].(bool)
			windows := 1
			if v, ok := body["windows"].(float64); ok {
				windows = int(v)
				mu.Lock()
				sentWindows = append(sentWindows, windows)
				mu.Unlock()
			}
			if !dry && body["windows"] == nil {
				t.Errorf("real begin carries no windows field: %v", body)
			}
			raw, _ := json.Marshal(map[string]any{
				"success": true, "accepted": true, "dry_run": dry,
				"pack_uuid": "55555555-5555-4555-8555-555555555555", "pack_name": "demo-pack",
				"pack_version": 1, "manifest_sha256": strings.Repeat("a", 64),
				"scope": "default:pack-demo", "sensitivity": "internal",
				"blocks": n, "window_size": 100, "windows": windows,
			})
			_, _ = w.Write(raw)
		case "/api/pack/import/window":
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read window body: %v", err)
			}
			var body struct {
				Window int `json:"window"`
				Blocks []struct {
					File string `json:"file"`
				} `json:"blocks"`
			}
			if err := json.Unmarshal(data, &body); err != nil {
				t.Errorf("decode window body: %v", err)
			}
			mu.Lock()
			windowReqs++
			windowBodies = append(windowBodies, data)
			done := windowReqs
			mu.Unlock()
			if len(data) > packfmt.MaxImportBodyBytes {
				t.Errorf("window body %d bytes over cap %d", len(data), packfmt.MaxImportBodyBytes)
			}
			results := make([]map[string]string, 0, len(body.Blocks))
			for _, b := range body.Blocks {
				results = append(results, map[string]string{"file": b.File, "action": "created"})
			}
			raw, _ := json.Marshal(map[string]any{
				"success": true, "pack_uuid": "55555555-5555-4555-8555-555555555555",
				"window": body.Window, "windows_done": done, "windows_total": 3, "results": results,
			})
			_, _ = w.Write(raw)
		case "/api/pack/import/finish":
			_, _ = w.Write([]byte(`{"success":true,"state":"complete","windows_done":3,"windows_total":3,` +
				`"blocks_present":100,"blocks_expected":100}`))
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	c := NewClientWithTimeout(Config{BaseURL: srv.URL, Key: "fixture-key"}, 20*time.Second, maxResponseSize)
	out, errOut, err := runPackImport(t, c, dir, "--scope", "default:pack-demo")
	if err != nil {
		t.Fatalf("import: %v (stdout %q stderr %q)", err, out, errOut)
	}
	mu.Lock()
	defer mu.Unlock()
	if beginCalls != 2 {
		t.Fatalf("begin calls = %d, want 2 (dry-run probe + real begin)", beginCalls)
	}
	if len(sentWindows) != 1 || sentWindows[0] != 3 {
		t.Fatalf("real begin windows = %v, want [3]", sentWindows)
	}
	if windowReqs != 3 {
		t.Fatalf("window requests = %d, want 3", windowReqs)
	}
	if !strings.Contains(out, "finish: complete") {
		t.Fatalf("stdout %q does not carry the complete verdict", out)
	}
}
