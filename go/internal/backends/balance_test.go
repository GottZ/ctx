package backends

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

// balance.md §2.1/§2.2/§2.4: which rows of a chain share the load, which
// sits out after a failure, and where a prompt-cache affinity homes.

func embedRow(id, name string, prio int, model string) Backend {
	return Backend{ID: id, Name: name, Trust: TrustFull, Roles: []string{RoleEmbed}, Priority: prio, Enabled: true,
		Scope: GlobalScope, ModelMap: map[string]ModelSpec{"default": {Model: model}}}
}

func hasModel(role string) func(*Backend) bool {
	return func(b *Backend) bool { return b.ModelFor(role).Model != "" }
}

func namesAt(chain []Backend, idx []int) []string {
	out := make([]string, len(idx))
	for k, i := range idx {
		out[k] = chain[i].Name
	}
	return out
}

// Equal priority AND the same model: one group. Another model at the same
// priority, another priority, another scope: not in it.
func TestBalancedGroupsInterchangeableRows(t *testing.T) {
	rows := []Backend{
		embedRow("1", "a", 50, "harrier"),
		embedRow("2", "b", 50, "qwen8b"),
		embedRow("3", "c", 50, "harrier"),
		embedRow("4", "d", 40, "harrier"),
		embedRow("5", "e", 50, "harrier"),
	}
	rows[4].Scope = "tenant-x"
	p := seedPool(rows)
	chain, err := p.Chain(RoleEmbed, SensPublic, "tenant-x")
	if err != nil {
		t.Fatal(err)
	}
	// Chain order: a, b, c, e (prio 50 by name), d.
	if got := namesAt(chain, []int{0, 1, 2, 3, 4}); !slices.Equal(got, []string{"a", "b", "c", "e", "d"}) {
		t.Fatalf("chain = %v", got)
	}
	members, stages := Balanced(chain, 0, RoleEmbed, hasModel(RoleEmbed), "")
	if got := namesAt(chain, members); !slices.Equal(got, []string{"a", "c"}) {
		t.Fatalf("group of a = %v, want [a c] (same priority, model and scope)", got)
	}
	if !slices.Equal(stages, []int{0, 0}) {
		t.Fatalf("stages without affinity = %v, want all 0", stages)
	}
	// The migration key: rows armed with embed_next form the group under it.
	chain[2].ModelMap = map[string]ModelSpec{"default": {Model: "harrier"}, "embed_next": {Model: "next"}}
	chain[0].ModelMap = map[string]ModelSpec{"default": {Model: "harrier"}, "embed_next": {Model: "next"}}
	chain[1].ModelMap = map[string]ModelSpec{"default": {Model: "qwen8b"}, "embed_next": {Model: "next"}}
	members, _ = Balanced(chain, 0, "embed_next", hasModel("embed_next"), "")
	if got := namesAt(chain, members); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("embed_next group of a = %v, want [a b c]", got)
	}
}

// A cooled row is no member of the non-cooled group of its priority.
func TestBalancedCooledRowsApart(t *testing.T) {
	p := seedPool([]Backend{embedRow("1", "a", 50, "m"), embedRow("2", "b", 50, "m")})
	p.ReportFailure("2", ClassTransport, 0)
	chain, _ := p.Chain(RoleEmbed, SensPublic, "")
	if chain[0].Name != "a" || !chain[1].Route.Cooled {
		t.Fatalf("chain = %v %+v", chain[0].Name, chain[1].Route)
	}
	members, _ := Balanced(chain, 0, RoleEmbed, hasModel(RoleEmbed), "")
	if got := namesAt(chain, members); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("group = %v, want [a]", got)
	}
}

// A row whose last attempt failed for its health sits out in its group (the
// fast failure attracts no load); a request-specific failure does not; a
// success ends it; when every member sits out, all of them are the group.
func TestBalancedFailedRowSitsOut(t *testing.T) {
	p := seedPool([]Backend{embedRow("1", "a", 50, "m"), embedRow("2", "b", 50, "m")})
	p.ReportFailure("1", ClassServerFault, 0) // no cooldown, but a health failure
	chain, _ := p.Chain(RoleEmbed, SensPublic, "")
	if !chain[0].Route.SitsOut || chain[0].Route.Cooled {
		t.Fatalf("a after a 500: %+v, want sits out, not cooled", chain[0].Route)
	}
	members, _ := Balanced(chain, 0, RoleEmbed, hasModel(RoleEmbed), "")
	if got := namesAt(chain, members); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("group = %v, want [b]", got)
	}

	p.ReportFailure("2", ClassBadRequest, 0) // request-specific: no sit-out
	chain, _ = p.Chain(RoleEmbed, SensPublic, "")
	if chain[1].Route.SitsOut {
		t.Fatal("a bad request made the row sit out")
	}

	p.ReportFailure("2", ClassTimeout, 0)
	chain, _ = p.Chain(RoleEmbed, SensPublic, "")
	members, _ = Balanced(chain, 0, RoleEmbed, hasModel(RoleEmbed), "")
	if got := namesAt(chain, members); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("both sit out: group = %v, want [a b]", got)
	}

	p.ReportSuccess("1")
	chain, _ = p.Chain(RoleEmbed, SensPublic, "")
	if chain[0].Route.SitsOut {
		t.Fatal("a success did not end the sit-out")
	}
}

// ageRow lets d pass for the health of row id: every instant it holds moves
// back by d.
func ageRow(p *Pool, id string, d time.Duration) {
	p.healthM.Lock()
	defer p.healthM.Unlock()
	h := p.health[id]
	for _, at := range []*time.Time{&h.cooldownUntil, &h.lastErrAt, &h.lastOK, &h.busyUntil, &h.sitOutUntil} {
		if !at.IsZero() {
			*at = at.Add(-d)
		}
	}
}

// A sit-out is the row's own state: a bad request that ends an attempt
// already running on the row (or a fallback through it) says nothing about
// the row's health and neither ends nor stretches the window the health
// failure opened; only a success or the window's end does.
func TestSitOutHoldsThroughALaterBadRequest(t *testing.T) {
	p := seedPool([]Backend{embedRow("1", "a", 50, "m"), embedRow("2", "b", 50, "m")})
	p.ReportFailure("1", ClassServerFault, 0) // health failure, no cooldown: sits out 30 s
	p.ReportFailure("1", ClassBadRequest, 0)  // an attempt that was already running
	chain, _ := p.Chain(RoleEmbed, SensPublic, "")
	if chain[0].Name != "a" || !chain[0].Route.SitsOut || chain[0].Route.Cooled {
		t.Fatalf("a after a 500 and a later bad request: %+v, want still sitting out", chain[0].Route)
	}
	if members, _ := Balanced(chain, 0, RoleEmbed, hasModel(RoleEmbed), ""); !slices.Equal(namesAt(chain, members), []string{"b"}) {
		t.Fatalf("group = %v, want [b] while a sits out", namesAt(chain, members))
	}
	ageRow(p, "1", 20*time.Second)
	if chain, _ = p.Chain(RoleEmbed, SensPublic, ""); !chain[0].Route.SitsOut {
		t.Fatal("20 s after the 500 the sit-out of its 30-s window is over")
	}
	ageRow(p, "1", 11*time.Second)
	if chain, _ = p.Chain(RoleEmbed, SensPublic, ""); chain[0].Route.SitsOut {
		t.Fatal("the sit-out outlived the window of the 500 (a bad request must not stretch it)")
	}
	if s := p.Status()[0]; s.ConsecutiveFails != 2 || s.LastErrorClass != ClassBadRequest.String() {
		t.Fatalf("status = fails %d, class %q; want the streak and the last class as before (2, bad_request)",
			s.ConsecutiveFails, s.LastErrorClass)
	}

	p.ReportFailure("1", ClassTimeout, 0)
	p.ReportFailure("1", ClassBadRequest, 0)
	if chain, _ = p.Chain(RoleEmbed, SensPublic, ""); !chain[0].Route.SitsOut {
		t.Fatal("a timeout and a later bad request: the sit-out ended early")
	}
	p.ReportSuccess("1")
	if chain, _ = p.Chain(RoleEmbed, SensPublic, ""); chain[0].Route.SitsOut {
		t.Fatal("a success did not end the sit-out")
	}
}

// The sit-out ends by itself: 30 s after the first failure, doubled per
// further failure up to the back-off cap.
func TestSitOutWindow(t *testing.T) {
	cases := []struct {
		fails int
		want  time.Duration
	}{{1, 30 * time.Second}, {2, time.Minute}, {3, 2 * time.Minute}, {6, failBackoffCap}, {40, failBackoffCap}}
	for _, c := range cases {
		if got := sitOutFor(c.fails); got != c.want {
			t.Errorf("sitOutFor(%d) = %v, want %v", c.fails, got, c.want)
		}
	}
	p := seedPool([]Backend{embedRow("1", "a", 50, "m"), embedRow("2", "b", 50, "m")})
	p.ReportFailure("1", ClassTimeout, 0)
	ageRow(p, "1", 31*time.Second)
	chain, _ := p.Chain(RoleEmbed, SensPublic, "")
	if chain[0].Route.SitsOut {
		t.Fatal("the sit-out outlived its window")
	}
}

// An affinity key homes a request on one member: stable for the key, the
// homes of many keys spread over the members, and removing a member moves
// only the keys that were homed there.
func TestBalancedAffinity(t *testing.T) {
	rows := []Backend{embedRow("id-a", "a", 50, "m"), embedRow("id-b", "b", 50, "m"), embedRow("id-c", "c", 50, "m")}
	p := seedPool(rows)
	chain, _ := p.Chain(RoleEmbed, SensPublic, "")
	home := func(chain []Backend, key string) string {
		members, stages := Balanced(chain, 0, RoleEmbed, hasModel(RoleEmbed), key)
		for k, s := range stages {
			if s == 0 {
				return chain[members[k]].Name
			}
		}
		t.Fatalf("no stage 0 for %q: %v", key, stages)
		return ""
	}
	members, stages := Balanced(chain, 0, RoleEmbed, hasModel(RoleEmbed), "conversation-1")
	if len(members) != 3 || !slices.Equal(slices.Sorted(slices.Values(stages)), []int{0, 1, 2}) {
		t.Fatalf("affinity stages = %v over %v, want a strict order", stages, members)
	}
	if h1, h2 := home(chain, "conversation-1"), home(chain, "conversation-1"); h1 != h2 {
		t.Fatal("the home of a key moved between two calls")
	}
	count := map[string]int{}
	homes := map[string]string{}
	for i := 0; i < 300; i++ {
		k := fmt.Sprintf("conversation-%d", i)
		h := home(chain, k)
		homes[k] = h
		count[h]++
	}
	for _, n := range []string{"a", "b", "c"} {
		if count[n] < 60 {
			t.Fatalf("homes over 300 keys = %v, one member got too few", count)
		}
	}
	// Remove c: only keys homed on c move.
	p2 := seedPool(rows[:2])
	chain2, _ := p2.Chain(RoleEmbed, SensPublic, "")
	for k, h := range homes {
		if h != "c" && home(chain2, k) != h {
			t.Fatalf("key %s moved from %s although its home stayed", k, h)
		}
	}
}

// A chain built by hand (no Pool.Chain mark) keeps its fixed order.
func TestBalancedOnlyPooledRows(t *testing.T) {
	chain := []Backend{embedRow("1", "a", 50, "m"), embedRow("2", "b", 50, "m")}
	members, _ := Balanced(chain, 0, RoleEmbed, hasModel(RoleEmbed), "")
	if got := namesAt(chain, members); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("hand-built chain group = %v, want [a]", got)
	}
}

// MoveTo pulls the chosen row forward and keeps the order of the rest.
func TestMoveTo(t *testing.T) {
	chain := []Backend{{Name: "a"}, {Name: "b"}, {Name: "c"}, {Name: "d"}}
	MoveTo(chain, 2, 0)
	if got := namesAt(chain, []int{0, 1, 2, 3}); !slices.Equal(got, []string{"c", "a", "b", "d"}) {
		t.Fatalf("MoveTo(2,0) = %v", got)
	}
	MoveTo(chain, 1, 1)
	if got := namesAt(chain, []int{0, 1, 2, 3}); !slices.Equal(got, []string{"c", "a", "b", "d"}) {
		t.Fatalf("MoveTo(1,1) = %v", got)
	}
}

// The affinity key travels in the context.
func TestAffinityContext(t *testing.T) {
	if AffinityFrom(context.Background()) != "" {
		t.Fatal("empty context carries a key")
	}
	if got := AffinityFrom(WithAffinity(context.Background(), "k")); got != "k" {
		t.Fatalf("AffinityFrom = %q", got)
	}
}

// The status names, per role, the rows that share the load and the rows of
// the same priority that keep a fixed order (another model) — scope-bound.
func TestStatusNamesBalancePeers(t *testing.T) {
	rows := []Backend{
		embedRow("1", "a", 50, "m"),
		embedRow("2", "b", 50, "m"),
		embedRow("3", "c", 50, "other"),
		embedRow("4", "d", 40, "m"),
		embedRow("5", "e", 50, "m"),
		embedRow("6", "f", 50, "m"),
	}
	rows[4].Scope = "tenant-x"
	rows[5].Enabled = false
	p := seedPool(rows)
	byName := map[string]BackendStatus{}
	for _, s := range p.Status() {
		byName[s.Name] = s
	}
	if got := byName["a"].SharesLoad[RoleEmbed]; !slices.Equal(got, []string{"b"}) {
		t.Fatalf("a shares with %v, want [b]", got)
	}
	if got := byName["a"].FixedOrder[RoleEmbed]; !slices.Equal(got, []string{"c"}) {
		t.Fatalf("a fixed order with %v, want [c]", got)
	}
	if len(byName["d"].SharesLoad) != 0 || len(byName["e"].SharesLoad) != 0 || len(byName["f"].SharesLoad) != 0 {
		t.Fatalf("d/e/f must share with nobody: %v %v %v", byName["d"].SharesLoad, byName["e"].SharesLoad, byName["f"].SharesLoad)
	}
}

// A row that resolves no model for a role is skipped by every walker of the
// role (llm.ChatChainVia's usable, Balanced's usable): the status names it
// neither as sharing the role's load nor as keeping a fixed order with it —
// not for itself, not as a peer of a row that has a model.
func TestStatusSkipsRowsWithoutModelForRole(t *testing.T) {
	chatRow := func(id, name, model string) Backend {
		b := Backend{ID: id, Name: name, Trust: TrustFull, Roles: []string{RoleChat}, Priority: 50, Enabled: true,
			Scope: GlobalScope}
		if model != "" {
			b.ModelMap = map[string]ModelSpec{RoleChat: {Model: model}}
		}
		return b
	}
	p := seedPool([]Backend{chatRow("1", "a", ""), chatRow("2", "b", ""), chatRow("3", "c", "m")})
	byName := map[string]BackendStatus{}
	for _, s := range p.Status() {
		byName[s.Name] = s
	}
	for _, n := range []string{"a", "b", "c"} {
		if s := byName[n]; len(s.SharesLoad[RoleChat]) != 0 || len(s.FixedOrder[RoleChat]) != 0 {
			t.Errorf("%s: shares_load %v, fixed_order %v — a row without a model for chat is no peer and has none",
				n, s.SharesLoad[RoleChat], s.FixedOrder[RoleChat])
		}
	}
}
