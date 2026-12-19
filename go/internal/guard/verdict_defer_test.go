package guard

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GottZ/ctx/internal/store"
)

// TestVerdictDeferReasonsAreTheStoreCodes: the codes the verdict pass writes
// are the set the read paths let through (store.GuardVerdictDeferCodes); a
// code missing there would be dropped from every answer, a code missing here
// could never be written.
func TestVerdictDeferReasonsAreTheStoreCodes(t *testing.T) {
	ours := []string{string(VerdictDeferBackend), string(VerdictDeferCut), string(VerdictDeferNoLetter), string(VerdictDeferStale), string(VerdictDeferStore), string(VerdictDeferNoBackend), string(VerdictDeferRejected), string(VerdictDeferPreempted), string(VerdictDeferNoRoom)}
	theirs := slices.Clone(store.GuardVerdictDeferCodes)
	slices.Sort(ours)
	slices.Sort(theirs)
	if !slices.Equal(ours, theirs) {
		t.Fatalf("guard reasons %v, store codes %v", ours, theirs)
	}
}

// noExec fails the test on any statement.
type noExec struct{ t *testing.T }

func (n noExec) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	n.t.Fatal("DeferVerdict ran a statement for a reason that is no code")
	return pgconn.CommandTag{}, nil
}

// TestDeferVerdictRefusesText: a reason that is no code — an error's text —
// is refused before any statement (review B2 of #635, round 2).
func TestDeferVerdictRefusesText(t *testing.T) {
	err := DeferVerdict(context.Background(), noExec{t}, "019f0000-0000-7000-8000-0000000000a1", time.Minute,
		`dream: guard verdict: Post "http://10.0.0.9:30000/v1/chat/completions": connection refused`, true)
	if err == nil {
		t.Fatal("DeferVerdict took an error text as its reason")
	}
}
