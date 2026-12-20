package backends

// FeedsEmbedCache reports whether row b, in a snapshot whose active disable
// profiles are disabledBy, writes the shared embed cache: it serves (enabled,
// no active profile disables it; the qualification Chain applies), it carries
// an embed role, and it is the operator's (only the operator's rows read or
// write context_embed_cache, embedcache.cacheable). The (host, protocol)
// pairs of these rows are the cache's coupled set: a change of that set
// flushes the cache (events.coupledSetOf).
func FeedsEmbedCache(b *Backend, disabledBy map[string]string) bool {
	if !b.Enabled || disabledBy[b.ID] != "" {
		return false
	}
	if !b.HasRole(RoleEmbed) && !b.HasRole(RoleDreamEmbed) {
		return false
	}
	return b.Scope == "" || b.Scope == GlobalScope
}

// FeedsEmbedCacheNow reports whether the connection identity of b, a row
// taken from a pool's chain, still feeds the shared embed cache in that
// pool's current snapshot: some row with b's host and protocol does
// (FeedsEmbedCache). An embed whose chain was built before a coupled change
// (a host or protocol moved, a profile ejected the row) can answer after the
// flush that change brought; its vector belongs to a host the cache no longer
// holds vectors of, and the embed cache drops it (issue #754). A row that came
// out of no pool's chain (a chain built by hand, a test chain) has nothing to
// be checked against and holds.
func (b *Backend) FeedsEmbedCacheNow() bool {
	p := b.Route.pool
	if p == nil {
		return true
	}
	snap := p.snap.Load()
	for i := range snap.backends {
		c := &snap.backends[i]
		if c.Host == b.Host && c.Protocol == b.Protocol && FeedsEmbedCache(c, snap.disabledBy) {
			return true
		}
	}
	return false
}
