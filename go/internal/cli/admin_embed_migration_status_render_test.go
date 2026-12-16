package cli

// PR #638 review (CodeRabbit, admin_embed_migration.go): `status --probe` on a
// terminal shows the probe's verdict and warning, or the probe's error.

import (
	"strings"
	"testing"
)

func TestEmbedMigrationStatusRendersTheProbe(t *testing.T) {
	ok := `{"success":true,"migration":{"id":"m1","status":"running","from_model":"a","to_model":"b","to_backend":"x",` +
		`"endpoint_probe":{"target_backend":"x","target_model":"b","reference_model":"a","distinct":true,"verdict":"cosine 0.41000 below 0.999: two models",` +
		`"unknown_name_answered":true,"warning":"x answers the model name \"ctx-probe-model-that-nobody-serves\""}}}`
	out := captureStdout(t, func() { _ = renderEmbedMigrationStatus([]byte(ok)) })
	for _, want := range []string{"two models", "nobody-serves"} {
		if !strings.Contains(out, want) {
			t.Errorf("status --probe output lacks %q:\n%s", want, out)
		}
	}
	failed := `{"success":true,"migration":{"id":"m1","status":"running","from_model":"a","to_model":"b","to_backend":"x",` +
		`"endpoint_probe_error":"embed-migration: endpoint probe: backend \"x\" is gone"}}`
	if out := captureStdout(t, func() { _ = renderEmbedMigrationStatus([]byte(failed)) }); !strings.Contains(out, "is gone") {
		t.Errorf("status --probe output lacks the probe error:\n%s", out)
	}
}
