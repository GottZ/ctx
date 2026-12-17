package cli

// Issue #666 on the CLI: the confirm's and the rollback's answer show the
// centroids the swap cleared and the next step; rollback and cleanup name
// their default target in --id; register says when it corrected a row.

import (
	"strings"
	"testing"
)

func TestEmbedMigrationConfirmShowsTheCentroidsAndTheNextStep(t *testing.T) {
	resp := `{"success":true,"id":"m1","from_model":"a","to_model":"b","post_watermark_pending":1,"centroids_cleared":74,` +
		`"next_steps":["the swap emptied graph_cluster_centroid (74 centroid(s)): run ctx manage overview-rebuild-start now"],"flipped_backends":["x"]}`
	out := captureStdout(t, func() { _ = renderConfirmTable([]byte(resp)) })
	for _, want := range []string{"centroids_cleared:", "74", "next: the swap emptied graph_cluster_centroid (74 centroid(s)): run ctx manage overview-rebuild-start now"} {
		if !strings.Contains(out, want) {
			t.Errorf("confirm output lacks %q:\n%s", want, out)
		}
	}
	if out := captureStdout(t, func() { _ = renderConfirmTable([]byte(`{"success":true,"id":"m1","next_steps":[]}`)) }); strings.Contains(out, "next:") {
		t.Errorf("confirm output without a next step shows one:\n%s", out)
	}
}

func TestEmbedMigrationRollbackAndCleanupNameTheirDefault(t *testing.T) {
	cmd := embedMigrationCmd(nil)
	for _, c := range []struct {
		action, want string
	}{
		{"rollback", "newest confirmed"},
		{"cleanup", "newest confirmed"},
		{"pause", "default: the active one)"},
	} {
		sub, _, err := cmd.Find([]string{c.action})
		if err != nil {
			t.Fatalf("%s: %v", c.action, err)
		}
		if f := sub.Flags().Lookup("id"); f == nil || !strings.Contains(f.Usage, c.want) {
			t.Errorf("%s --id help = %v, want it to contain %q", c.action, f, c.want)
		}
	}
}
