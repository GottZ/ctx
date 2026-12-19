package callarchive

import (
	"context"
	"slices"
	"testing"
)

// TestWithSite is the call context of a call site outside the chat chain
// (#680 layer 3): off it leaves ctx as it is; on it names the pipeline, the
// sorted scopes and blocks, the sensitivity, the caller, the inputs and the
// group of ctx; a call that carries the caller's own text gets the owner's
// home scope and tenant, and no context without an owner; a call over
// blocks alone takes no owner, also when ctx has one.
func TestWithSite(t *testing.T) {
	t.Cleanup(func() { SetEnabled(nil) })
	site := Site{Sensitivity: "internal", Caller: "key-1", Inputs: map[string]string{"text": "q"},
		Scopes: []string{"s2", "s1", "s2"}, BlockIDs: []string{"b2", "b1"}}

	SetEnabled(nil)
	if ctx, id := WithSite(context.Background(), "query-embed", site); CallFrom(ctx) != nil || id != "" {
		t.Fatal("recording off: a call context was set")
	}

	SetEnabled(func() bool { return true })
	ctx, id := WithSite(WithGroup(context.Background(), "g-1"), "embed-backfill", site)
	c := CallFrom(ctx)
	if c == nil || id == "" || c.ID != id {
		t.Fatalf("recording on: call %+v, id %q", c, id)
	}
	if c.Pipeline != "embed-backfill" || c.Group != "g-1" || c.Sensitivity != "internal" || c.Caller != "key-1" ||
		!slices.Equal(c.Scopes, []string{"s1", "s2"}) || !slices.Equal(c.BlockIDs, []string{"b1", "b2"}) ||
		string(c.Inputs) != `{"text":"q"}` {
		t.Errorf("call %+v", c)
	}
	if c.HomeScope != "" || c.HomeTenant != "" {
		t.Errorf("a call over blocks took an owner: home %q tenant %q", c.HomeScope, c.HomeTenant)
	}

	owned := WithOwner(context.Background(), Owner{Tenant: "t-1", HomeScope: "home"})
	if ctx, _ := WithSite(owned, "embed-backfill", site); CallFrom(ctx).HomeScope != "" {
		t.Error("a call over blocks in a request took the request's owner")
	}

	forCaller := Site{Sensitivity: "internal", ForCaller: true, Scopes: []string{"s1"}}
	if ctx, id := WithSite(context.Background(), "query-embed", forCaller); CallFrom(ctx) != nil || id != "" {
		t.Error("the caller's text without an owner got a call context")
	}
	ctx, _ = WithSite(owned, "query-rerank", forCaller)
	c = CallFrom(ctx)
	if c == nil || c.HomeScope != "home" || c.HomeTenant != "t-1" || !slices.Equal(c.Scopes, []string{"home", "s1"}) || !c.Anchored() {
		t.Errorf("the caller's call %+v: want the owner's home scope among the scopes and as its anchor", c)
	}
	if c.Inputs != nil {
		t.Errorf("no inputs: %q, want none", c.Inputs)
	}
}
