//go:build integration

package handler

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/store"
)

// TestGuardStatsVerdictPass (issue #673): guard-stats says when a verdict
// pass last started and how many passes in a row this process has
// skipped since its own (a pass in the dispatcher's fallback that found no gap in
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
	// Another ctxd of the store announces a pass (issue #691, point 4): the
	// last pass is that one, what this process skipped stays its own.
	guard.NoteVerdictPassSkipped(at.Add(4 * time.Minute))
	guard.NoteVerdictPassHeard(at.Add(5 * time.Minute))
	m = f.guardStatsAnswer(t)
	if v, _ := m["verdict_last_pass_at"].(string); v != at.Add(5*time.Minute).Format(time.RFC3339) {
		t.Errorf("verdict_last_pass_at = %v after another instance's pass, want %s", m["verdict_last_pass_at"], at.Add(5*time.Minute).Format(time.RFC3339))
	}
	if v, _ := m["verdict_skipped_passes"].(float64); v != 1 {
		t.Errorf("verdict_skipped_passes = %v after another instance's pass, want this process's 1", m["verdict_skipped_passes"])
	}
}

// TestGuardStatsVerdictPassFieldsServerAdminOnly (issue #691, point 2): the
// two fields of the verdict pass speak of the whole instance, not of the
// caller's read scopes — a growing verdict_skipped_passes says that somebody's
// interactive requests kept the pass from a gap. Only a server-admin's answer
// carries them. A member's and a tenant-admin's answer lack the two keys
// (absent, not null: null means "no pass yet") and nothing else.
func TestGuardStatsVerdictPassFieldsServerAdminOnly(t *testing.T) {
	f := newGuardStatsFixture(t)
	at := time.Date(2026, 12, 21, 9, 30, 0, 0, time.UTC)
	guard.NoteVerdictPass(at)
	guard.NoteVerdictPassSkipped(at.Add(time.Minute))
	fields := []string{"verdict_last_pass_at", "verdict_skipped_passes"}

	admin := f.guardStatsAnswerOf(t, f.adminKey())
	if v, _ := admin["verdict_last_pass_at"].(string); v != at.Format(time.RFC3339) {
		t.Errorf("server-admin: verdict_last_pass_at = %v, want %s", admin["verdict_last_pass_at"], at.Format(time.RFC3339))
	}
	if v, _ := admin["verdict_skipped_passes"].(float64); v != 1 {
		t.Errorf("server-admin: verdict_skipped_passes = %v, want 1", admin["verdict_skipped_passes"])
	}

	tenantID, member := f.tenantKey("gs691")
	k, tenantAdmin, err := store.CreateApiKey(f.ctx, f.pool, "k-gs691-admin", "gs691", nil, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(f.ctx, `UPDATE context_api_keys SET tenant_role = $2 WHERE id = $1::uuid`, k.ID, string(auth.RoleAdmin)); err != nil {
		t.Fatal(err)
	}
	for raw, role := range map[string]auth.Role{member: auth.RoleMember, tenantAdmin: auth.RoleAdmin} {
		if ar := f.auth(raw); ar.TenantRole != role || ar.IsAdmin {
			t.Fatalf("setup: key = role %q, server-admin %v, want %q without server-admin", ar.TenantRole, ar.IsAdmin, role)
		}
	}
	want := slices.DeleteFunc(slices.Sorted(maps.Keys(admin)), func(k string) bool { return slices.Contains(fields, k) })
	for who, raw := range map[string]string{"member": member, "tenant-admin": tenantAdmin} {
		m := f.guardStatsAnswerOf(t, raw)
		for _, field := range fields {
			if v, ok := m[field]; ok {
				t.Errorf("%s: the answer carries %s = %v, want it absent", who, field, v)
			}
		}
		if got := slices.Sorted(maps.Keys(m)); !slices.Equal(got, want) {
			t.Errorf("%s: keys %v, want the server-admin's without the two: %v", who, got, want)
		}
	}
}
