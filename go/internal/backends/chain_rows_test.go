package backends

import (
	"fmt"
	"slices"
	"testing"
)

// TestChainRowsAreTheRowsOfChain: ChainRows and Chain resolve to the same
// rows, in the same cooldown state, for every role, sensitivity and tenant of
// the ceilings' fixture; a prompt budget is derived from the rows the call
// will walk (#745).
func TestChainRowsAreTheRowsOfChain(t *testing.T) {
	p := NewPool(nil, nil)
	row := func(id string, trust Trust, scope string, roles ...string) Backend {
		return Backend{ID: id, Name: id, Trust: trust, Scope: scope, Enabled: true, Roles: roles, NumCtx: 1000 + len(id)}
	}
	off := row("off", TrustFull, "", RoleDream)
	off.Enabled = false
	p.SeedSnapshotDisabledByForTest([]Backend{
		row("full", TrustFull, GlobalScope, RoleDream, RoleDigest),
		row("public", TrustPublic, GlobalScope, RoleDream),
		row("own", TrustNonPersonal, "t1", RoleDream),
		row("ejected", TrustFull, GlobalScope, RoleDream),
		off,
	}, map[string]string{"ejected": "eject"})
	p.ReportFailure("full", ClassTransport, 0) // in cooldown: still a row of the chain, marked
	names := func(rows []Backend) []string {
		out := make([]string, 0, len(rows))
		for _, b := range rows {
			out = append(out, fmt.Sprint(b.ID, " cooled ", b.Route.Cooled))
		}
		slices.Sort(out)
		return out
	}
	for _, role := range []string{RoleDream, RoleDigest, RoleChat} {
		for _, sens := range SensitivityLevels {
			for _, tenant := range []string{"", "t1", "t2", "_global"} {
				chain, err := p.Chain(role, sens, tenant)
				rows := p.ChainRows(role, sens, tenant)
				if !slices.Equal(names(rows), names(chain)) || (err != nil) != (len(rows) == 0) {
					t.Errorf("%s at %s for %q: rows %v, chain %v (err %v)", role, sens, tenant, names(rows), names(chain), err)
				}
			}
		}
	}
}
