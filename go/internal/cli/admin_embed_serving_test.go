package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// Issue #669: `ctx admin embed-migration serving <model>` sends manage
// embed-migration-serving with the model and shows what decides while it
// serves — the calibration's thresholds, the type and settings rows whose own
// value counts or not, the rows probed; and (issue #702) the vectors of the
// model it found and what the guard decided before, kept as it is.
func TestEmbedMigrationServingSendsTheModelAndShowsTheThresholds(t *testing.T) {
	answer := `{"success":true,"model":"harrier-oss-v1-0.6b","changed":true,` +
		`"calibration":{"guard":{"threshold_duplicate":0.995,"threshold_review":0.935,"types":{"issue":{"threshold_duplicate":0.99,"threshold_review":0.925}}},"source":"measured"},` +
		`"type_thresholds":[{"scope":"_global","name":"issue","threshold_duplicate":0.97,"threshold_review":0.9,"written_under":"","applies":false}],` +
		`"cosine_settings":[{"key":"query.semantic_floor","scope":"_global","written_under":"","applies":false}],` +
		`"probed_backends":[],"stored_vectors":11,"tenant_vectors":[{"scope":"acme","model":"own-embed","vectors":3}],"centroids_cleared":2,` +
		`"next_steps":["the naming emptied graph_cluster_centroid (2 centroid(s)): run ctx manage overview-rebuild-start"],` +
		`"guard_decisions_kept":{"archived_dups":2,"flagged":4}}`
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	getClient := func() (*Client, error) {
		return &Client{BaseURL: srv.URL, Key: "test-key", HTTPClient: srv.Client()}, nil
	}
	root := &cobra.Command{Use: "ctx", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(embedMigrationCmd(getClient))
	root.SetArgs([]string{"embed-migration", "serving", "harrier-oss-v1-0.6b", "--confirm-tenant-embed-rows"})
	piped := captureStdout(t, func() {
		if err := root.Execute(); err != nil {
			t.Errorf("serving: %v", err)
		}
	})
	data, _ := got["data"].(map[string]any)
	if got["action"] != "embed-migration-serving" || data["model_key"] != "harrier-oss-v1-0.6b" || data["confirm_tenant_embed_rows"] != true {
		t.Errorf("request = %v, want action embed-migration-serving with model_key and the statement about the tenants' rows", got)
	}
	if !strings.Contains(piped, `"model": "harrier-oss-v1-0.6b"`) {
		t.Errorf("piped output = %s, want the answer as JSON", piped)
	}
	var b strings.Builder
	if err := renderEmbedServing(&b, []byte(answer)); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		"serving model: harrier-oss-v1-0.6b (named now)",
		"duplicate 0.995, review 0.935",
		"issue: duplicate 0.99, review 0.925",
		"do not count while it serves",
		"_global/issue: duplicate 0.97, review 0.9 (written while no model was named)",
		"query.semantic_floor@_global",
		"probed: none",
		"stored vectors: 11 of the model",
		"stored vectors of own-embed in acme: 3, written by the tenant's own row",
		"next: the naming emptied graph_cluster_centroid (2 centroid(s))",
		"kept as decided: 2 archived as duplicates, 4 flagged for review",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}
