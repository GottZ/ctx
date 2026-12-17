package backends

import (
	"errors"
	"slices"
	"testing"
)

// A row that proved to lead back to this instance (fedhop.Observe:
// MarkSelfLoop on an echo of the own hop token or the own instance id) leaves
// every chain (design/04 §4.5, wave F-W11 in this branch): visible in the
// status with how long it stays out, taken back when its URL or class
// changes, when it answers a call, after failover.LoopHold.
func TestSelfLoopRowLeavesTheChains(t *testing.T) {
	self := busyRow("self", 80, ProviderCtx, LocalityLAN, "m")
	other := busyRow("other", 70, ProviderLlamaCpp, LocalityLocal, "m")
	p := seedPool([]Backend{self, other})
	p.MarkSelfLoop("self")
	p.MarkSelfLoop("no-such-row") // ignored

	chain, err := p.Chain(RoleChat, SensPublic, "")
	if err != nil || !slices.Equal(names(chain), []string{"other"}) {
		t.Fatalf("chain %v (%v), want [other]: the self-loop row is out", names(chain), err)
	}
	var st BackendStatus
	for _, s := range p.Status() {
		if s.Name == "self" {
			st = s
		}
	}
	if !slices.Contains(st.Hints, HintSelfLoop) || st.SelfLoopRemaining <= 0 || st.ConsecutiveFails != 0 {
		t.Fatalf("status of the self-loop row %+v: want hint %q, remaining seconds, no failure", st, HintSelfLoop)
	}
	// Alone in its role the chain is empty, with the reason, and the trust
	// ceiling agrees (TestTrustCeilingsMatchChain's invariant).
	alone := seedPool([]Backend{self})
	alone.MarkSelfLoop("self")
	_, err = alone.Chain(RoleChat, SensPublic, "")
	var ne *ErrNoEligibleBackend
	if !errors.As(err, &ne) || len(ne.Excluded) != 1 || ne.Excluded[0].Backend != "self" {
		t.Fatalf("alone: %v, want an empty chain naming the self-loop row", err)
	}
	if c := alone.TrustCeilings(RoleChat); c.Shared != -1 {
		t.Fatalf("trust ceiling %d with the only row out, want -1", c.Shared)
	}

	// Same URL after a reload: still out. A corrected URL: back at once.
	p.SeedSnapshotForTest([]Backend{self, other})
	if chain, _ := p.Chain(RoleChat, SensPublic, ""); len(chain) != 1 {
		t.Fatalf("an unchanged reload took the mark back: %v", names(chain))
	}
	moved := self
	moved.Host = "http://elsewhere:1"
	p.SeedSnapshotForTest([]Backend{moved, other})
	if chain, _ := p.Chain(RoleChat, SensPublic, ""); len(chain) != 2 {
		t.Fatalf("a corrected URL is still out: %v", names(chain))
	}
	// A success takes it back too.
	p.SeedSnapshotForTest([]Backend{self, other})
	p.MarkSelfLoop("self")
	p.ReportSuccess("self")
	if chain, _ := p.Chain(RoleChat, SensPublic, ""); len(chain) != 2 {
		t.Fatalf("a row that answered is still out: %v", names(chain))
	}
}
