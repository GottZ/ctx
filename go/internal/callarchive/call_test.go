package callarchive

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestCallAsksTheAdmissionWithItsOwnFields (#698 point F): a call of the
// chat chain asks the recorder's admission with what WithSite asks for a
// site — pipeline, sensitivity, the caller's tenant, its scopes, its anchor
// — and without a recorder nothing is refused.
func TestCallAsksTheAdmissionWithItsOwnFields(t *testing.T) {
	t.Cleanup(func() { SetSiteCheck(nil) })
	blocks := NewCall("guard-verdict")
	blocks.Sensitivity, blocks.Scopes, blocks.BlockIDs = "internal", []string{"s1"}, []string{"b1"}
	caller := NewCall("query-translate")
	caller.Sensitivity, caller.Scopes, caller.HomeScope, caller.HomeTenant = "personal", []string{"home"}, "home", "t-1"
	unanchored := NewCall("query-translate")
	unanchored.Scopes, unanchored.HomeScope = []string{"home"}, "home"
	noScope := NewCall("guard-verdict")
	noScope.BlockIDs = []string{"b1"}
	wide := NewCall("gateway-chat")
	wide.Consumer, wide.HomeTenant = "k-1", "t-1" // a consumer without a tenant scope
	if why := blocks.Refused(); why != 0 {
		t.Fatalf("without a recorder: refused %d", why)
	}
	var asked siteAsk
	SetSiteCheck(func(pipeline, sensitivity, tenant string, scopes []string, anchored bool) Refusal {
		asked = siteAsk{pipeline, sensitivity, tenant, scopes, anchored}
		return RefusedBudget
	})
	for _, c := range []struct {
		name string
		call *Call
		want siteAsk
	}{
		{"over blocks", blocks, siteAsk{"guard-verdict", "internal", "", []string{"s1"}, true}},
		{"for a caller", caller, siteAsk{"query-translate", "personal", "t-1", []string{"home"}, true}},
		{"a home scope without its tenant", unanchored, siteAsk{"query-translate", "", "", []string{"home"}, false}},
		{"blocks without a scope", noScope, siteAsk{"guard-verdict", "", "", nil, false}},
		{"a consumer without a scope", wide, siteAsk{"gateway-chat", "", "t-1", nil, true}},
	} {
		if why := c.call.Refused(); why != RefusedBudget {
			t.Errorf("%s: refusal %d, want the admission's answer", c.name, why)
		}
		if asked.pipeline != c.want.pipeline || asked.sensitivity != c.want.sensitivity || asked.tenant != c.want.tenant ||
			!slices.Equal(asked.scopes, c.want.scopes) || asked.anchored != c.want.anchored {
			t.Errorf("%s: asked %+v, want %+v", c.name, asked, c.want)
		}
	}
}

// TestCallAge: a call knows how long ago it was made; one built without
// NewCall says 0, and its attempts then count from their own start.
func TestCallAge(t *testing.T) {
	c := NewCall("guard-verdict")
	time.Sleep(5 * time.Millisecond)
	if a := c.Age(); a < 5*time.Millisecond || a > time.Minute {
		t.Errorf("age %v after 5 ms", a)
	}
	if a := (&Call{}).Age(); a != 0 {
		t.Errorf("a call without a start is %v old, want 0", a)
	}
}

// TestZoneNameOfLocal (#698 point I): "Local" names the zone of the process
// that wrote it. The inputs of a builder that renders a clock name the zone
// itself: TZ's, or the one /etc/localtime links to; every other name stays,
// and "Local" where nothing names a zone.
func TestZoneNameOfLocal(t *testing.T) {
	for _, n := range []string{"UTC", "Europe/Berlin", ""} {
		if got := ZoneName(n); got != n {
			t.Errorf("ZoneName(%q) = %q, want it unchanged", n, got)
		}
	}
	old := time.Local
	t.Cleanup(func() { time.Local = old })
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	time.Local = berlin // what the runtime does for TZ=Europe/Berlin
	if got := ZoneName("Local"); got != "Europe/Berlin" {
		t.Errorf("ZoneName(Local) under TZ=Europe/Berlin = %q", got)
	}

	dir := t.TempDir()
	link := func(target string) string {
		p := filepath.Join(dir, "l"+filepath.Base(target))
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if got := linkedZone(link("/usr/share/zoneinfo/America/Argentina/Ushuaia")); got != "America/Argentina/Ushuaia" {
		t.Errorf("the linked zone is %q", got)
	}
	if got := linkedZone(link("/usr/share/zoneinfo/No/Such")); got != "Local" {
		t.Errorf("a link to no zone reads %q, want Local", got)
	}
	plain := filepath.Join(dir, "plain")
	if err := os.WriteFile(plain, []byte("TZif"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := linkedZone(plain); got != "Local" {
		t.Errorf("a file that is no link reads %q, want Local", got)
	}
}
