package callarchive

import (
	"context"
	"slices"
	"sync/atomic"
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

// countedInputs counts how often the archive marshals a call's inputs.
type countedInputs struct{ n *atomic.Int32 }

func (c countedInputs) MarshalJSON() ([]byte, error) {
	c.n.Add(1)
	return []byte(`{"text":"q"}`), nil
}

// siteAsk is one question WithSite put to the installed check.
type siteAsk struct {
	pipeline, sensitivity, tenant string
	scopes                        []string
	anchored                      bool
}

// TestWithSiteAsksTheArchiveBeforeItMarshals (#748, the rule of #680 layer
// 2): WithSite asks the recorder's admission (SetSiteCheck) before it
// builds anything, with the call's pipeline, sensitivity, the caller's
// tenant for a call that acts for the caller, the blocks' scopes and the
// anchor. A refused call marshals no input, gets no call context — also
// where an outer context carried one — and carries its refusal for the
// recorder to count; an admitted one is built as before, its inputs
// marshalled once. Without a check every call is built while recording is
// on.
func TestWithSiteAsksTheArchiveBeforeItMarshals(t *testing.T) {
	t.Cleanup(func() {
		SetEnabled(nil)
		SetSiteCheck(nil)
	})
	SetEnabled(func() bool { return true })
	var marshalled atomic.Int32
	var asked []siteAsk
	answer := Refusal(0)
	SetSiteCheck(func(pipeline, sensitivity, tenant string, scopes []string, anchored bool) Refusal {
		asked = append(asked, siteAsk{pipeline, sensitivity, tenant, scopes, anchored})
		return answer
	})
	blocks := Site{Sensitivity: "internal", Inputs: countedInputs{&marshalled}, Scopes: []string{"s2", "s1"}, BlockIDs: []string{"b1"}}
	outer := WithCall(context.Background(), NewCall("guard-verdict"))
	for _, why := range []Refusal{RefusedUnlisted, RefusedSensitivity, RefusedTenant, RefusedBudget} {
		answer, asked = why, nil
		ctx, id := WithSite(outer, "embed-backfill", blocks)
		if id != "" || CallFrom(ctx) != nil || RefusalFrom(ctx) != why {
			t.Errorf("refused (%d): id %q, call %v, refusal %d — want none, none and the reason", why, id, CallFrom(ctx), RefusalFrom(ctx))
		}
		if len(asked) != 1 || asked[0].pipeline != "embed-backfill" || asked[0].sensitivity != "internal" || asked[0].tenant != "" ||
			!slices.Equal(asked[0].scopes, []string{"s2", "s1"}) || !asked[0].anchored {
			t.Errorf("refused (%d): asked %+v, want the pipeline, the sensitivity, no tenant, the blocks' scopes, anchored", why, asked)
		}
	}
	if n := marshalled.Load(); n != 0 {
		t.Fatalf("refused calls marshalled their inputs %d times, want never", n)
	}

	answer = 0
	ctx, id := WithSite(context.Background(), "embed-backfill", blocks)
	if c := CallFrom(ctx); c == nil || c.ID != id || string(c.Inputs) != `{"text":"q"}` || RefusalFrom(ctx) != 0 || marshalled.Load() != 1 {
		t.Errorf("admitted: call %+v id %q, %d marshals — want the call with its inputs, marshalled once", c, id, marshalled.Load())
	}

	// The anchor as the recorder reads it (Call.Anchored, Begin's scopes).
	cases := []struct {
		name     string
		ctx      context.Context
		site     Site
		tenant   string
		anchored bool
	}{
		{"blocks without a scope", context.Background(), Site{BlockIDs: []string{"b1"}, Scopes: []string{""}}, "", false},
		{"scopes without a block", context.Background(), Site{Scopes: []string{"s1"}}, "", false},
		{"the caller's text, an owner with a tenant", WithOwner(context.Background(), Owner{Tenant: "t-1", HomeScope: "home"}),
			Site{ForCaller: true, Scopes: []string{"s1"}, BlockIDs: []string{"b1"}}, "t-1", true},
		{"the caller's text, an owner without a tenant", WithOwner(context.Background(), Owner{HomeScope: "home"}),
			Site{ForCaller: true, Scopes: []string{"s1"}, BlockIDs: []string{"b1"}}, "", false},
		{"blocks in a request: no owner joins", WithOwner(context.Background(), Owner{Tenant: "t-1", HomeScope: "home"}),
			Site{Scopes: []string{"s1"}, BlockIDs: []string{"b1"}}, "", true},
	}
	for _, c := range cases {
		asked = nil
		WithSite(c.ctx, "query-rerank", c.site)
		if len(asked) != 1 || asked[0].tenant != c.tenant || asked[0].anchored != c.anchored {
			t.Errorf("%s: asked %+v, want tenant %q anchored %v", c.name, asked, c.tenant, c.anchored)
		}
	}
	// A call for the caller without an owner is asked nothing: no context.
	asked = nil
	if ctx, _ := WithSite(context.Background(), "query-embed", Site{ForCaller: true}); len(asked) != 0 || CallFrom(ctx) != nil || RefusalFrom(ctx) != 0 {
		t.Errorf("the caller's text without an owner: asked %d, call %v, refusal %d — want no question and no context", len(asked), CallFrom(ctx), RefusalFrom(ctx))
	}

	SetSiteCheck(nil)
	if ctx, id := WithSite(context.Background(), "embed-backfill", blocks); CallFrom(ctx) == nil || id == "" {
		t.Error("without an installed check: no call context")
	}
}

// TestOntoCarriesTheCallOrItsRefusal: a wire attempt on a context of its
// own (a lease's) gets the call of the call site's context, or its refusal,
// and nothing without either.
func TestOntoCarriesTheCallOrItsRefusal(t *testing.T) {
	type k struct{}
	lease := context.WithValue(context.Background(), k{}, "lease")
	c := NewCall("embed-backfill")
	ctx, got := Onto(lease, WithCall(context.Background(), c))
	if got != c || CallFrom(ctx) != c || ctx.Value(k{}) != "lease" {
		t.Errorf("a call: got %v on %v", got, ctx)
	}
	ctx, got = Onto(lease, WithRefusal(WithCall(context.Background(), c), RefusedTenant))
	if got != nil || CallFrom(ctx) != nil || RefusalFrom(ctx) != RefusedTenant || ctx.Value(k{}) != "lease" {
		t.Errorf("a refusal: got %v, refusal %d", got, RefusalFrom(ctx))
	}
	if ctx, got := Onto(lease, context.Background()); got != nil || ctx != lease {
		t.Error("neither: the lease's context changed")
	}
	if WithRefusal(lease, 0) != lease {
		t.Error("no refusal changed the context")
	}
}
