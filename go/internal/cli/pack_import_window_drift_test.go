package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestPackImportAbortsOnWindowSizeDrift: the CLI compares the
// window_size of the dry-run probe begin with the real begin and aborts with
// exit 1 BEFORE sending the first window when the server's batch cap shrank
// between the two (otherwise a planned window would fail 413 size_cap after the
// real begin already wrote the open import row). A fresh run re-probes and
// plans against the current cap; already written blocks of the same version
// are unchanged, so the run heals.
func TestPackImportAbortsOnWindowSizeDrift(t *testing.T) {
	dir := writeFixturePack(t, nil)
	var (
		mu          sync.Mutex
		realBegins  int
		windowCalls int
		finishCalls int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/pack/import/begin":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			dry, _ := body["dry_run"].(bool)
			windows := 1
			if v, ok := body["windows"].(float64); ok {
				windows = int(v)
			}
			mu.Lock()
			windowSize := 50
			if dry && realBegins == 0 {
				// Probe answered before the server's batch cap shrank.
				windowSize = 100
			}
			if !dry {
				realBegins++
			}
			mu.Unlock()
			raw, _ := json.Marshal(map[string]any{
				"success": true, "accepted": true, "dry_run": dry,
				"pack_uuid": "66666666-6666-4666-8666-666666666666", "pack_name": "demo-pack",
				"pack_version": 1, "manifest_sha256": strings.Repeat("a", 64),
				"scope": "default:pack-demo", "sensitivity": "internal",
				"blocks": 1, "window_size": windowSize, "windows": windows,
			})
			_, _ = w.Write(raw)
		case "/api/pack/import/window":
			mu.Lock()
			windowCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"success":true,"pack_uuid":"66666666-6666-4666-8666-666666666666",` +
				`"window":0,"windows_done":1,"windows_total":1,` +
				`"results":[{"file":"blocks/0001-demo.md","action":"created"}]}`))
		case "/api/pack/import/finish":
			mu.Lock()
			finishCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"success":true,"state":"complete","windows_done":1,"windows_total":1,` +
				`"blocks_present":1,"blocks_expected":1}`))
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	c := NewClientWithTimeout(Config{BaseURL: srv.URL, Key: "fixture-key"}, 5*time.Second, maxResponseSize)

	// Run 1: probe says 100, real begin says 50. Must exit 1 before any window.
	_, errOut, err := runPackImport(t, c, dir, "--scope", "default:pack-demo")
	if err == nil {
		t.Fatal("window_size drift must abort the import")
	}
	mu.Lock()
	gotWindowCalls, gotFinishCalls := windowCalls, finishCalls
	mu.Unlock()
	if gotWindowCalls != 0 || gotFinishCalls != 0 {
		t.Fatalf("drift run called window/finish %d/%d times, want 0/0 (abort before first window)",
			gotWindowCalls, gotFinishCalls)
	}
	if msg := err.Error() + errOut; !strings.Contains(msg, "window_size") ||
		!strings.Contains(msg, "re-plan") || !strings.Contains(msg, "unchanged") {
		t.Fatalf("drift message %q must name window_size, re-plan and unchanged resume", msg)
	}

	// Run 2: a fresh probe sees the shrunken cap (50) and matches the real
	// begin (50); the import proceeds and completes.
	_, errOut2, err := runPackImport(t, c, dir, "--scope", "default:pack-demo")
	if err != nil {
		t.Fatalf("re-run after drift: %v (stderr %q)", err, errOut2)
	}
	mu.Lock()
	defer mu.Unlock()
	if windowCalls != 1 || finishCalls != 1 {
		t.Fatalf("re-run called window/finish %d/%d times, want 1/1", windowCalls, finishCalls)
	}
}
