package failover

import "testing"

func TestParsePolicy(t *testing.T) {
	for in, want := range map[string]Policy{"": PolicyCtx, "ctx": PolicyCtx, " Local ": PolicyLocal, "ANY": PolicyAny} {
		got, ok := ParsePolicy(in)
		if !ok || got != want {
			t.Errorf("ParsePolicy(%q) = %v, %v — want %v", in, got, ok, want)
		}
		if in != "" && got.String() != want.String() {
			t.Errorf("String of %q = %q", in, got.String())
		}
	}
	if got, ok := ParsePolicy("cloud"); ok || got != PolicyCtx {
		t.Errorf("unknown value = %v, %v — want ctx (the narrowest), false", got, ok)
	}
}

// The table of design/04 E-04-12 with the background rule: a peer always,
// an own engine for a person under local or any, a far row for a person
// under any only; background work the peers only.
func TestKeeps(t *testing.T) {
	type key struct {
		p      Policy
		r      Reach
		urgent bool
	}
	want := map[key]bool{
		{PolicyCtx, ReachPeer, true}: true, {PolicyCtx, ReachOwn, true}: false, {PolicyCtx, ReachFar, true}: false,
		{PolicyLocal, ReachPeer, true}: true, {PolicyLocal, ReachOwn, true}: true, {PolicyLocal, ReachFar, true}: false,
		{PolicyAny, ReachPeer, true}: true, {PolicyAny, ReachOwn, true}: true, {PolicyAny, ReachFar, true}: true,
	}
	for _, p := range []Policy{PolicyCtx, PolicyLocal, PolicyAny} {
		for _, r := range []Reach{ReachPeer, ReachOwn, ReachFar} {
			if got := p.Keeps(r, true); got != want[key{p, r, true}] {
				t.Errorf("urgent %s keeps reach %d = %v", p, r, got)
			}
			if got := p.Keeps(r, false); got != (r == ReachPeer) {
				t.Errorf("background %s keeps reach %d = %v, want peers only", p, r, got)
			}
			// The busy row's own group: peer and own always, far as Keeps.
			if got := p.GroupKeeps(r, false); got != (r != ReachFar) {
				t.Errorf("background group %s keeps reach %d = %v", p, r, got)
			}
			if got, w := p.GroupKeeps(r, true), r != ReachFar || p == PolicyAny; got != w {
				t.Errorf("urgent group %s keeps reach %d = %v, want %v", p, r, got, w)
			}
		}
	}
}

func TestCurrentPolicy(t *testing.T) {
	SetPolicySource(nil)
	if CurrentPolicy() != PolicyCtx {
		t.Fatal("without a source the policy is not ctx")
	}
	SetPolicySource(func() Policy { return PolicyAny })
	defer SetPolicySource(nil)
	if CurrentPolicy() != PolicyAny {
		t.Fatal("the source is not read")
	}
}
