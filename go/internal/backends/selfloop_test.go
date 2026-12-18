package backends

import (
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/GottZ/ctx/internal/fedhop"
)

// A row that proved to lead back to this instance (fedhop.Observe:
// MarkSelfLoop on an echo of the own hop token or the own instance id) leaves
// every chain (design/04 §4.5, wave F-W11 in this branch): visible in the
// status with how long it stays out, taken back when its URL or class
// changes, when it serves a call without naming this instance, after
// failover.LoopHold.
func TestSelfLoopRowLeavesTheChains(t *testing.T) {
	self := busyRow("self", 80, ProviderCtx, LocalityLAN, "m")
	other := busyRow("other", 70, ProviderLlamaCpp, LocalityLocal, "m")
	p := seedPool([]Backend{self, other})
	p.MarkSelfLoop("self", loopFingerprint(&self))
	p.MarkSelfLoop("no-such-row", loopFingerprint(&self)) // ignored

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
	alone.MarkSelfLoop("self", loopFingerprint(&self))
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
	// A 2xx answer that does not name this instance takes it back too
	// (fedhop.Observe ⇒ NoteServed) — the walker's success report alone
	// does not (TestSelfLoopProofOfASuccessfulAnswerStays).
	p.SeedSnapshotForTest([]Backend{self, other})
	p.MarkSelfLoop("self", loopFingerprint(&self))
	p.ReportSuccess("self")
	if chain, _ := p.Chain(RoleChat, SensPublic, ""); len(chain) != 1 {
		t.Fatalf("a success report took the mark back: %v", names(chain))
	}
	p.NoteServed("self", loopFingerprint(&self))
	p.NoteServed("no-such-row", loopFingerprint(&self)) // ignored
	if chain, _ := p.Chain(RoleChat, SensPublic, ""); len(chain) != 2 {
		t.Fatalf("a row that served is still out: %v", names(chain))
	}
}

// An answer that names this instance's own id in Ctx-Instance is the proof
// itself, a 2xx one too (the call came back here and was served here): the
// walker's success report of that same call does not take the mark back (the
// review of F-W11, finding 4 — Observe marked, ReportSuccess cleared it in
// the same call). A 2xx answer of the row that does not name this instance
// does: the row leads somewhere that serves.
func TestSelfLoopProofOfASuccessfulAnswerStays(t *testing.T) {
	self := busyRow("self", 80, ProviderGeneric, LocalityLAN, "m")
	other := busyRow("other", 70, ProviderLlamaCpp, LocalityLocal, "m")
	p := seedPool([]Backend{self, other})
	id := fedhop.NewIdentity("6f1c2c9e-4d0b-4a52-9a43-0c3f5e1d2b7a", []byte("this instance's key, 32 bytes!!!"))
	ctx := fedhop.WithObserver(fedhop.WithIdentity(t.Context(), id), p)
	target := self.HopTarget(fedhop.WireChat)

	// The walk: the answer is observed, then the walker reports the success.
	if err := fedhop.Observe(ctx, target, http.StatusOK, http.Header{fedhop.HeaderInstance: {id.ID}}); err != nil {
		t.Fatal(err)
	}
	p.ReportSuccess("self")
	if chain, _ := p.Chain(RoleChat, SensPublic, ""); !slices.Equal(names(chain), []string{"other"}) {
		t.Fatalf("chain %v after a 2xx naming this instance and its success report, want [other]: the proof took itself back", names(chain))
	}
	// A 2xx answer of the row that names no instance (or another one): back.
	if err := fedhop.Observe(ctx, target, http.StatusOK, http.Header{}); err != nil {
		t.Fatal(err)
	}
	if chain, _ := p.Chain(RoleChat, SensPublic, ""); !slices.Equal(names(chain), []string{"self", "other"}) {
		t.Fatalf("chain %v after a 2xx of the row that does not name this instance, want [self other]", names(chain))
	}
}
