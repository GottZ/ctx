// ctx pack remove — the CLI half.
package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func runPackRemove(t *testing.T, c *Client, args ...string) (string, error) {
	t.Helper()
	cmd := packRemoveCmd(func() (*Client, error) { return c, nil })
	var out, errOut strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestPackRemoveDryRunSendsRemoveAndPrintsCount(t *testing.T) {
	var gotPath string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"dry_run":true,"scope":"default:pack-demo",` +
			`"pack_uuid":"11111111-1111-4111-8111-111111111111","purge":true,` +
			`"would_archive":2,"would_purge":1}`))
	}))
	defer srv.Close()
	c := NewClientWithTimeout(Config{BaseURL: srv.URL, Key: "fixture-key"}, 5*time.Second, maxResponseSize)

	out, err := runPackRemove(t, c, "--pack-uuid", "11111111-1111-4111-8111-111111111111",
		"--scope", "default:pack-demo", "--purge", "--dry-run")
	if err != nil {
		t.Fatalf("pack remove --dry-run: %v", err)
	}
	if gotPath != "/api/pack/remove" {
		t.Fatalf("path = %q, want /api/pack/remove", gotPath)
	}
	if body["pack_uuid"] != "11111111-1111-4111-8111-111111111111" || body["scope"] != "default:pack-demo" ||
		body["purge"] != true || body["dry_run"] != true {
		t.Fatalf("body = %v, want pack_uuid, scope, purge=true, dry_run=true", body)
	}
	if !strings.Contains(out, "would archive 2") || !strings.Contains(out, "purge 1") {
		t.Fatalf("stdout %q does not report would_archive / would_purge", out)
	}
}

func TestPackRemoveMapsEnvelopeFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":false,"error":"gate failure"}`))
	}))
	defer srv.Close()
	c := NewClientWithTimeout(Config{BaseURL: srv.URL, Key: "fixture-key"}, 5*time.Second, maxResponseSize)

	_, err := runPackRemove(t, c, "--pack-uuid", "11111111-1111-4111-8111-111111111111",
		"--scope", "default:pack-demo")
	if err == nil || !strings.Contains(err.Error(), "gate failure") {
		t.Fatalf("err = %v, want the server reason gate failure", err)
	}
}

func TestPackRemoveAdminKeyHint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"success":false,"error":"admin key required"}`))
	}))
	defer srv.Close()
	c := NewClientWithTimeout(Config{BaseURL: srv.URL, Key: "fixture-key"}, 5*time.Second, maxResponseSize)

	_, err := runPackRemove(t, c, "--pack-uuid", "11111111-1111-4111-8111-111111111111",
		"--scope", "default:pack-demo")
	if err == nil || !strings.Contains(err.Error(), "needs an admin or tenant-admin key") {
		t.Fatalf("err = %v, want the admin/tenant-admin hint on the 403", err)
	}
}
