//go:build integration

package handler

import (
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/guard"
)

// TestGuardStatsVerdictPass (issue #673): guard-stats says when this
// process's verdict pass last started and how many passes in a row it has
// skipped since (a pass in the dispatcher's fallback that found no gap in
// the interactive demand within its interval). The scheduler books both
// through guard.NoteVerdictPass and guard.NoteVerdictPassSkipped; the
// answer reads them as the scheduler left them.
func TestGuardStatsVerdictPass(t *testing.T) {
	f := newGuardStatsFixture(t)
	at := time.Date(2026, 12, 17, 14, 6, 0, 0, time.UTC)
	guard.NoteVerdictPass(at)
	guard.NoteVerdictPassSkipped(at.Add(time.Minute))
	guard.NoteVerdictPassSkipped(at.Add(2 * time.Minute))
	m := f.guardStatsAnswer(t)
	if v, ok := m["verdict_last_pass_at"].(string); !ok || v != at.Format(time.RFC3339) {
		t.Errorf("verdict_last_pass_at = %v (present %v), want %s", m["verdict_last_pass_at"], ok, at.Format(time.RFC3339))
	}
	if v, ok := m["verdict_skipped_passes"].(float64); !ok || v != 2 {
		t.Errorf("verdict_skipped_passes = %v (present %v), want 2", m["verdict_skipped_passes"], ok)
	}
	guard.NoteVerdictPass(at.Add(3 * time.Minute))
	m = f.guardStatsAnswer(t)
	if v, _ := m["verdict_skipped_passes"].(float64); v != 0 {
		t.Errorf("verdict_skipped_passes = %v after a pass ran, want 0", m["verdict_skipped_passes"])
	}
	if v, _ := m["verdict_last_pass_at"].(string); v != at.Add(3*time.Minute).Format(time.RFC3339) {
		t.Errorf("verdict_last_pass_at = %v after the next pass, want %s", m["verdict_last_pass_at"], at.Add(3*time.Minute).Format(time.RFC3339))
	}
}
