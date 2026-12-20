package backends

import "testing"

// TestFeedsEmbedCacheNow: a row of a pool's chain still feeds the embed cache
// while the pool's current snapshot holds a feeding row with its host and
// protocol (issue #754). Every coupled change that takes the pair out of the
// cache's set ends it; a change that keeps the pair does not.
func TestFeedsEmbedCacheNow(t *testing.T) {
	feed := func(id, host string) Backend {
		return Backend{ID: id, Name: id, Host: host, Protocol: ProtocolOllama, Scope: GlobalScope, Enabled: true,
			Trust: TrustFull, Roles: []string{RoleEmbed}, Priority: 10,
			ModelMap: map[string]ModelSpec{"default": {Model: "m"}}}
	}
	old := feed("old", "http://old:11434")

	for _, tc := range []struct {
		name   string
		change func(p *Pool)
		holds  bool
	}{
		{"unchanged", func(*Pool) {}, true},
		{"reloaded_without_a_coupled_change", func(p *Pool) { p.SeedSnapshotForTest([]Backend{old}) }, true},
		{"another_host_added", func(p *Pool) { p.SeedSnapshotForTest([]Backend{old, feed("new", "http://new:11434")}) }, true},
		{"same_pair_on_another_row", func(p *Pool) { p.SeedSnapshotForTest([]Backend{feed("twin", old.Host)}) }, true},
		{"host_moved", func(p *Pool) {
			b := old
			b.Host = "http://new:11434"
			p.SeedSnapshotForTest([]Backend{b})
		}, false},
		{"protocol_changed", func(p *Pool) {
			b := old
			b.Protocol = ProtocolOpenAI
			p.SeedSnapshotForTest([]Backend{b})
		}, false},
		{"disabled", func(p *Pool) {
			b := old
			b.Enabled = false
			p.SeedSnapshotForTest([]Backend{b, feed("new", "http://new:11434")})
		}, false},
		{"ejected_by_a_profile", func(p *Pool) {
			p.SeedSnapshotDisabledByForTest([]Backend{old, feed("new", "http://new:11434")}, map[string]string{old.ID: "eject"})
		}, false},
		{"embed_role_taken_away", func(p *Pool) {
			b := old
			b.Roles = []string{RoleChat}
			p.SeedSnapshotForTest([]Backend{b, feed("new", "http://new:11434")})
		}, false},
		{"pair_left_on_a_tenant_row_only", func(p *Pool) {
			b := old
			b.Scope = "acme"
			p.SeedSnapshotForTest([]Backend{b, feed("new", "http://new:11434")})
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewPool(nil, nil)
			p.SeedSnapshotForTest([]Backend{old})
			chain, err := p.Chain(RoleEmbed, SensPublic, GlobalScope)
			if err != nil || len(chain) != 1 {
				t.Fatalf("premise: a chain of the row; got %d rows, err %v", len(chain), err)
			}
			tc.change(p)
			if got := chain[0].FeedsEmbedCacheNow(); got != tc.holds {
				t.Errorf("FeedsEmbedCacheNow = %v, want %v", got, tc.holds)
			}
		})
	}

	t.Run("row_of_no_pools_chain", func(t *testing.T) {
		b := old
		b.Host = "http://anywhere:1"
		if !b.FeedsEmbedCacheNow() {
			t.Error("a row built by hand has nothing to be checked against and must hold")
		}
	})
}
