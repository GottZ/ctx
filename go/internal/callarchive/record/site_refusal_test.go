package record

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/httpx"
)

// TestSiteRefusalIsBeginsAdmissionAhead (#748): the admission a call site
// asks before it builds a call context (callarchive.WithSite) refuses what
// Begin refuses, for the reason Begin counts, in Begin's order, and admits
// what Begin admits — a call it admits is built and recorded as before. One
// refusal goes beyond Begin's early checks: the caller's tenant not listed,
// which the writer refuses (skipped_tenant) when Begin does not know the
// home scope's tenant yet.
func TestSiteRefusalIsBeginsAdmissionAhead(t *testing.T) {
	const block = "019f0000-0000-7000-8000-0000000000aa"
	type site struct {
		pipeline, sensitivity string
		scopes, blocks        []string
		owner                 *callarchive.Owner // a call for the caller
	}
	bg := func(scopes ...string) site {
		return site{pipeline: "guard-verdict", sensitivity: "internal", scopes: scopes, blocks: []string{block}}
	}
	cases := []struct {
		name  string
		site  site
		setup func(r *Recorder, pol *Policy)
		want  callarchive.Refusal
		// beyond: Begin admits the call; the writer refuses it.
		beyond bool
	}{
		{name: "admitted", site: bg("s1")},
		{name: "pipeline not listed", site: site{pipeline: "query-synthesize", sensitivity: "internal", scopes: []string{"s1"}, blocks: []string{block}},
			want: callarchive.RefusedUnlisted},
		{name: "pipeline before sensitivity", site: site{pipeline: "query-synthesize", sensitivity: "credentials", scopes: []string{"s1"}},
			want: callarchive.RefusedUnlisted},
		{name: "above the ceiling", site: site{pipeline: "guard-verdict", sensitivity: "credentials", scopes: []string{"s1"}, blocks: []string{block}},
			want: callarchive.RefusedSensitivity},
		{name: "no sensitivity ranks as credentials", site: site{pipeline: "guard-verdict", scopes: []string{"s1"}, blocks: []string{block}},
			want: callarchive.RefusedSensitivity},
		{name: "sensitivity before the anchor", site: site{pipeline: "guard-verdict", sensitivity: "credentials", scopes: []string{"s1"}},
			want: callarchive.RefusedSensitivity},
		{name: "no block, no caller", site: site{pipeline: "guard-verdict", sensitivity: "internal", scopes: []string{"s1"}},
			want: callarchive.RefusedTenant},
		{name: "no scope", site: bg(), want: callarchive.RefusedTenant},
		{name: "a scope of a tenant known to be off", site: bg("s1", "s-off"),
			setup: func(r *Recorder, _ *Policy) {
				r.tenantOf.Store("s-off", tenantSeen{tenant: "t-off", at: time.Now()})
			}, want: callarchive.RefusedTenant},
		{name: "a stale cache entry keeps nothing out", site: bg("s-stale"),
			setup: func(r *Recorder, _ *Policy) {
				r.tenantOf.Store("s-stale", tenantSeen{tenant: "t-off", at: time.Now().Add(-2 * tenantCacheTTL)})
			}},
		{name: "the caller of a listed tenant", site: site{pipeline: "guard-verdict", sensitivity: "internal",
			owner: &callarchive.Owner{Tenant: "t-on", HomeScope: "home"}}},
		{name: "the caller of a tenant without a name", site: site{pipeline: "guard-verdict", sensitivity: "internal", scopes: []string{"s1"}, blocks: []string{block},
			owner: &callarchive.Owner{HomeScope: "home"}}, want: callarchive.RefusedTenant},
		{name: "the caller of a tenant not listed", site: site{pipeline: "guard-verdict", sensitivity: "internal",
			owner: &callarchive.Owner{Tenant: "t-off", HomeScope: "home"}}, want: callarchive.RefusedTenant, beyond: true},
		{name: "the caller's home scope known under a tenant that does not record", site: site{pipeline: "guard-verdict", sensitivity: "internal",
			owner: &callarchive.Owner{Tenant: "t-on", HomeScope: "home"}},
			setup: func(r *Recorder, _ *Policy) {
				r.tenantOf.Store("home", tenantSeen{tenant: "t-former", at: time.Now()})
			}, want: callarchive.RefusedTenant},
		{name: "the pipeline's share is full", site: bg("s1"),
			setup: func(r *Recorder, pol *Policy) {
				pol.MaxBytes = 1000
				r.budget.base["guard-verdict"] = 1000
			}, want: callarchive.RefusedBudget},
		{name: "the anchor before the budget", site: site{pipeline: "guard-verdict", sensitivity: "internal", scopes: []string{"s1"}},
			setup: func(r *Recorder, pol *Policy) {
				pol.MaxBytes = 1000
				r.budget.base["guard-verdict"] = 1000
			}, want: callarchive.RefusedTenant},
		{name: "recording off refuses nothing", site: site{pipeline: "query-synthesize"},
			setup: func(_ *Recorder, pol *Policy) { pol.Record = false }},
	}
	reasonOf := func(before, after Stats) callarchive.Refusal {
		switch {
		case after.SkippedUnlisted > before.SkippedUnlisted:
			return callarchive.RefusedUnlisted
		case after.SkippedSensitivity > before.SkippedSensitivity:
			return callarchive.RefusedSensitivity
		case after.SkippedTenant > before.SkippedTenant:
			return callarchive.RefusedTenant
		case after.SkippedBudget > before.SkippedBudget:
			return callarchive.RefusedBudget
		}
		return 0
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pol := testPolicy()
			r := New(Options{Policy: func() Policy { return pol }})
			if c.setup != nil {
				c.setup(r, &pol)
			}
			// The site's question, as callarchive.WithSite asks it: a call
			// for the caller names the home scope too.
			tenant, anchored, scopes := "", len(c.site.blocks) > 0 && len(c.site.scopes) > 0, c.site.scopes
			if c.site.owner != nil {
				tenant, anchored = c.site.owner.Tenant, c.site.owner.Tenant != ""
				scopes = append(slices.Clip(scopes), c.site.owner.HomeScope)
			}
			got := r.siteRefusal(c.site.pipeline, c.site.sensitivity, tenant, scopes, anchored)
			if got != c.want {
				t.Fatalf("siteRefusal = %d, want %d", got, c.want)
			}
			// The call WithSite would have built, at Begin.
			call := callarchive.NewCall(c.site.pipeline)
			call.Sensitivity, call.Scopes, call.BlockIDs = c.site.sensitivity, callarchive.SortedSet(c.site.scopes...), c.site.blocks
			ctx := context.Background()
			if c.site.owner != nil {
				ctx = callarchive.WithOwner(ctx, *c.site.owner)
				call.Own(ctx)
			}
			before := r.Stats()
			a := r.Begin(callarchive.WithCall(ctx, call), httpx.WireOpenAIEmbed, "/v1/embeddings", []byte("{}"))
			begun := reasonOf(before, r.Stats())
			switch {
			case c.beyond:
				if a == nil {
					t.Errorf("Begin refused (%d) a call it admits today; the writer refuses it", begun)
				}
			case got == 0 && pol.Record && a == nil:
				t.Errorf("the site admits, Begin refuses (%d)", begun)
			case got != 0 && (a != nil || begun != got):
				t.Errorf("the site refuses (%d), Begin admitted %v and counted %d", got, a != nil, begun)
			}
		})
	}
}

// TestBeginCountsARefusalUnderItsReason: an attempt that carries its call
// site's refusal (callarchive.WithRefusal) is counted under that reason, as
// Begin counted the refused call; an attempt without a call context and
// without a refusal is skipped_no_context. Neither is admitted.
func TestBeginCountsARefusalUnderItsReason(t *testing.T) {
	pol := testPolicy()
	r := New(Options{Policy: func() Policy { return pol }})
	ctx := context.Background()
	for _, why := range []callarchive.Refusal{0, callarchive.RefusedUnlisted, callarchive.RefusedSensitivity,
		callarchive.RefusedTenant, callarchive.RefusedBudget, callarchive.RefusedTenant} {
		if a := r.Begin(callarchive.WithRefusal(ctx, why), httpx.WireOpenAIEmbed, "/v1/embeddings", []byte("{}")); a != nil {
			t.Fatalf("refusal %d admitted", why)
		}
	}
	s := r.Stats()
	if s.SkippedNoContext != 1 || s.SkippedUnlisted != 1 || s.SkippedSensitivity != 1 || s.SkippedTenant != 2 || s.SkippedBudget != 1 {
		t.Errorf("counters %+v, want one each and two for the tenant", s)
	}
	pol.Record = false
	before := r.Stats()
	r.Begin(callarchive.WithRefusal(ctx, callarchive.RefusedTenant), httpx.WireOpenAIEmbed, "/", []byte("{}"))
	if !reflect.DeepEqual(r.Stats(), before) {
		t.Error("recording off counted a refusal")
	}
}

// TestSiteRefusalSeesTheCallersHomeScope (#751, the comment on the bot
// review of #748): a call for the caller names the caller's home scope only
// once WithSite adds it (Call.Own), so the site's admission is asked about
// it too. A home scope the writer last read under a tenant that does not
// record — a former owner, its entry still fresh — is refused at the site,
// as Begin refuses the call: before, the site admitted it (the caller's
// tenant is listed), marshalled its inputs and returned a call id for an
// attempt Begin then refused. The same home scope under the caller's own
// tenant stays admitted.
func TestSiteRefusalSeesTheCallersHomeScope(t *testing.T) {
	t.Cleanup(func() {
		Install(nil)
		callarchive.SetEnabled(nil)
	})
	callarchive.SetEnabled(func() bool { return true })
	pol := testPolicy()
	r := New(Options{Policy: func() Policy { return pol }})
	Install(r)
	owned := callarchive.WithOwner(context.Background(), callarchive.Owner{Tenant: "t-on", HomeScope: "home"})
	marshalled := 0
	site := callarchive.Site{Sensitivity: "internal", ForCaller: true, Inputs: countMarshal{&marshalled}}

	r.tenantOf.Store("home", tenantSeen{tenant: "t-former", at: time.Now()})
	ctx, id := callarchive.WithSite(owned, "guard-verdict", site)
	if id != "" || callarchive.RefusalFrom(ctx) != callarchive.RefusedTenant || marshalled != 0 {
		t.Errorf("home scope known under a tenant that does not record: id %q, refusal %d, inputs marshalled %d times — want the tenant's refusal and nothing marshalled",
			id, callarchive.RefusalFrom(ctx), marshalled)
	}
	call := callarchive.NewCall("guard-verdict")
	call.Sensitivity = "internal"
	call.Own(owned)
	if a := r.Begin(callarchive.WithCall(owned, call), httpx.WireOpenAIEmbed, "/v1/embeddings", []byte("{}")); a != nil {
		t.Error("Begin admitted the call the site refuses")
	}

	r.tenantOf.Store("home", tenantSeen{tenant: "t-on", at: time.Now()})
	if ctx, id := callarchive.WithSite(owned, "guard-verdict", site); id == "" || callarchive.CallFrom(ctx) == nil || marshalled != 1 {
		t.Errorf("home scope known under the caller's listed tenant: id %q, marshalled %d — want the call built", id, marshalled)
	}
}

// countMarshal counts its marshals (the site marshals the inputs of a call
// it admits only).
type countMarshal struct{ n *int }

func (c countMarshal) MarshalJSON() ([]byte, error) {
	*c.n++
	return []byte(`{}`), nil
}

// TestInstallInstallsTheSiteCheck: the installed recorder is the admission
// callarchive.WithSite asks; without one every call is built.
func TestInstallInstallsTheSiteCheck(t *testing.T) {
	t.Cleanup(func() {
		Install(nil)
		callarchive.SetEnabled(nil)
	})
	callarchive.SetEnabled(func() bool { return true })
	pol := testPolicy()
	Install(New(Options{Policy: func() Policy { return pol }}))
	site := callarchive.Site{Sensitivity: "internal", Scopes: []string{"s1"}, BlockIDs: []string{"019f0000-0000-7000-8000-0000000000aa"}}
	ctx, id := callarchive.WithSite(context.Background(), "embed-backfill", site)
	if id != "" || callarchive.RefusalFrom(ctx) != callarchive.RefusedUnlisted {
		t.Errorf("installed: id %q, refusal %d — want the pipeline's refusal", id, callarchive.RefusalFrom(ctx))
	}
	if ctx, id := callarchive.WithSite(context.Background(), "guard-verdict", site); id == "" || callarchive.CallFrom(ctx) == nil {
		t.Error("installed: an admitted call got no call context")
	}
	Install(nil)
	if ctx, id := callarchive.WithSite(context.Background(), "embed-backfill", site); id == "" || callarchive.CallFrom(ctx) == nil {
		t.Error("removed: the check still refuses")
	}
}
