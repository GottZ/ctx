package store

// The pack mark's client-side half without a database (migration 204).
// The end-to-end proof is
// handler/pack_protected_integration_test.go, which drives the real write
// surfaces; this file pins the two primitives they rest on so they stay
// covered by `go test -short` — CI does not run the integration tag, and a
// security invariant whose only gate needs Docker is a gate that stops running.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestStripPackKeys(t *testing.T) {
	t.Run("nil stays nil", func(t *testing.T) {
		if got := stripPackKeys(nil); got != nil {
			t.Fatalf("stripPackKeys(nil) = %v, want nil", got)
		}
	})

	t.Run("a document without a pack key is returned as it is", func(t *testing.T) {
		in := map[string]any{"note": "kept", "guard_status": "clean"}
		got := stripPackKeys(in)
		if len(got) != len(in) || got["note"] != "kept" {
			t.Fatalf("stripPackKeys dropped an ordinary key: %v", got)
		}
	})

	t.Run("exactly the six mark keys are dropped, other pack_ keys stay, the caller's map is untouched", func(t *testing.T) {
		wantKeys := []string{
			"pack_name", "pack_uuid", "pack_version", "pack_id", "pack_sha256", "pack_manifest_sha256",
		}
		if !slices.Equal(PackMarkKeys[:], wantKeys) {
			t.Fatalf("PackMarkKeys = %v, want exactly %v", PackMarkKeys, wantKeys)
		}
		in := map[string]any{
			"pack_name":            "infra-runbooks",
			"pack_uuid":            "019a0000-0000-7000-8000-0000000000a1",
			"pack_version":         float64(3),
			"pack_id":              "restart-pve",
			"pack_sha256":          strings.Repeat("a", 64),
			"pack_manifest_sha256": strings.Repeat("b", 64),
			// Not mark keys: the prefix "pack_" is no boundary anymore. A client's
			// revised). A client's pack_size/pack_manager/package are ordinary
			// metadata and must survive — dropping them is silent data loss.
			"pack_size":    float64(3),
			"pack_manager": "npm",
			"package":      "not a mark",
			"note":         "kept",
			"is_meta":      true,
			"priority":     float64(1),
		}
		got := stripPackKeys(in)
		for _, k := range PackMarkKeys {
			if v, ok := got[k]; ok {
				t.Errorf("mark key %q survived the strip as %v", k, v)
			}
		}
		for _, k := range []string{"pack_size", "pack_manager", "package", "note", "is_meta", "priority"} {
			if got[k] != in[k] {
				t.Errorf("%q = %v, want %v", k, got[k], in[k])
			}
		}
		if len(got) != len(in)-len(PackMarkKeys) {
			t.Errorf("len = %d, want %d", len(got), len(in)-len(PackMarkKeys))
		}
		// The caller's map is a caller's document: a copy, never an edit.
		if in["pack_name"] != "infra-runbooks" || in["pack_size"] != float64(3) {
			t.Errorf("stripPackKeys mutated the caller's map: %v", in)
		}
	})
}

func TestPackGateSQL(t *testing.T) {
	// The CONFLICT half: a row carrying the mark is never updated. The
	// predicate is the qualified, COALESCEd form provenanceGateSQL uses, so a
	// NULL metadata counts as "no mark" and a live row is refused.
	gate, args := packGateSQL([]any{"a", "b"})
	if !strings.Contains(gate, "NOT COALESCE(context_blocks.metadata ? '"+packNameKey+"', false)") {
		t.Errorf("gate = %q, want the NOT-COALESCEd pack test", gate)
	}
	if len(args) != 2 {
		t.Errorf("packGateSQL appended %d argument(s), want none", len(args)-2)
	}

	// The by-id half: the WHERE conjunct the client writes carry.
	if !strings.Contains(notPackSQL, "metadata ? '"+packNameKey+"'") {
		t.Errorf("notPackSQL = %q, want a test on %q", notPackSQL, packNameKey)
	}
	if !strings.Contains(notServerMarkedSQL, notDerivedSQL) || !strings.Contains(notServerMarkedSQL, notPackSQL) {
		t.Errorf("notServerMarkedSQL = %q, want both exclusions", notServerMarkedSQL)
	}
}

// probeRower fails every statement: packClaimed's shortcut must answer
// (false, nil) for a scope outside "<tenant-slug>:pack-<name>" without
// sending a query. This is the red-side probe: before the shortcut the probe
// ran on EVERY fresh insert (a catalog read plus the identity probe, neither
// of which a pack identity index covered).
type probeRower struct{ queries int }

type probeRow struct{}

var errProbeReached = errors.New("pack claim probe reached the database")

func (probeRow) Scan(...any) error { return errProbeReached }

func (p *probeRower) QueryRow(context.Context, string, ...any) pgx.Row {
	p.queries++
	return probeRow{}
}

func TestPackClaimedSkipsNonPackScopes(t *testing.T) {
	ctx := context.Background()
	nonPack := []string{
		"", "private", "shared", "acme:work", "acme:pack-", "acme:pack-x:y",
		":pack-x", "acme:packx", "acme:PACK-x", "pack-x",
	}
	for _, scope := range nonPack {
		q := &probeRower{}
		claimed, err := packClaimed(ctx, q, "pack-runbooks", "title", scope)
		if err != nil || claimed {
			t.Errorf("packClaimed(scope=%q) = (%v, %v), want (false, nil) — no probe for a scope outside the pack convention", scope, claimed, err)
		}
		if q.queries != 0 {
			t.Errorf("packClaimed(scope=%q) ran %d query/queries, want 0 (the convention shortcut must answer before any statement)", scope, q.queries)
		}
	}

	// A scope under the convention must reach the database. The fake fails
	// the statement; that is fine — reaching it is what this pins.
	for _, scope := range []string{"acme:pack-x", "acme:pack-fixture", "acme-2:pack-my-pack"} {
		q := &probeRower{}
		if _, err := packClaimed(ctx, q, "pack-runbooks", "title", scope); err == nil {
			t.Errorf("packClaimed(scope=%q) returned nil error against a failing rower, want the probe error", scope)
		}
		if q.queries == 0 {
			t.Errorf("packClaimed(scope=%q) ran 0 queries, want the probe to reach the database", scope)
		}
	}
}

// TestPackScopeConvention pins the shortcut's grammar: exactly the import
// convention "<tenant-slug>:pack-<name>" is probed; every other scope
// answers false without a statement. (The permissive parse accepts a slug or
// name it does not validate — a superset of real import scopes can only add
// probes, never miss a pack block.)
func TestPackScopeConvention(t *testing.T) {
	yes := []string{
		"acme:pack-x", "acme:pack-fixture", "a:pack-b",
		"acme-2:pack-my-pack", "acme:pack-0",
	}
	no := []string{
		"", "private", "shared", "acme", "acme:work", ":pack-x", "acme:pack-",
		"acme:pack", "acme:packx", "acme:PACK-x", "pack-x", "acme:pack-x:y",
		"acme:work:pack-x", "acme: pack-x",
	}
	for _, scope := range yes {
		if !packScopeConvention(scope) {
			t.Errorf("packScopeConvention(%q) = false, want true", scope)
		}
	}
	for _, scope := range no {
		if packScopeConvention(scope) {
			t.Errorf("packScopeConvention(%q) = true, want false", scope)
		}
	}
}
