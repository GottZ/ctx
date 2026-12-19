// The CLI forwards the two lifecycle begin flags only when set.
package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPackImportForwardsLifecycleFlags(t *testing.T) {
	dir := writeFixturePack(t, nil)
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"accepted":true,"dry_run":true,` +
			`"pack_uuid":"11111111-1111-4111-8111-111111111111","pack_name":"demo-pack","pack_version":2,` +
			`"manifest_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",` +
			`"scope":"default:pack-demo","sensitivity":"internal","blocks":1,"window_size":100,"windows":1}`))
	}))
	defer srv.Close()
	c := NewClientWithTimeout(Config{BaseURL: srv.URL, Key: "fixture-key"}, 5*time.Second, maxResponseSize)

	if _, _, err := runPackImport(t, c, dir, "--scope", "default:pack-demo", "--dry-run",
		"--confirm-version-jump", "--adopt-new-identity"); err != nil {
		t.Fatalf("import with flags: %v", err)
	}
	if body["confirm_version_jump"] != true || body["adopt_new_identity"] != true {
		t.Fatalf("begin body = %v, want both lifecycle flags forwarded", body)
	}
}
