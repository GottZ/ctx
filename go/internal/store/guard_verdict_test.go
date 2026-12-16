package store

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
)

// failingQuerier answers every query with an error.
type failingQuerier struct{ calls int }

func (f *failingQuerier) Query(context.Context, string, ...any) (pgx.Rows, error) {
	f.calls++
	return nil, errors.New("connection lost")
}

// TestRedactGuardVerdictsFailsClosed: when the readability probe fails, every
// block that carries a verdict loses all three keys, the rest of its metadata
// stays, the caller's map is not modified, and the error comes back for the
// log. Blocks without a verdict cost no statement.
func TestRedactGuardVerdictsFailsClosed(t *testing.T) {
	stored := map[string]any{"guard_matched_id": "019f3310-0000-7000-9000-00000000a001", "guard_similarity": 0.95,
		"guard_is_cross_scope": true, "guard_status": "needs_review", "source": "kept"}
	flagged := &Block{Metadata: stored}
	plain := &Block{Metadata: map[string]any{"source": "plain"}}
	q := &failingQuerier{}
	if err := RedactGuardVerdicts(context.Background(), q, []string{"work"}, flagged, nil, plain); err == nil {
		t.Fatal("a failed probe returned no error")
	}
	for _, k := range guardVerdictKeys {
		if _, has := flagged.Metadata[k]; has {
			t.Errorf("after a failed probe the answer still carries %s: %v", k, flagged.Metadata)
		}
	}
	if flagged.Metadata["source"] != "kept" || flagged.Metadata["guard_status"] != "needs_review" {
		t.Errorf("the redaction took more than the verdict keys: %v", flagged.Metadata)
	}
	if _, has := stored["guard_matched_id"]; !has {
		t.Error("the redaction modified the caller's metadata map in place")
	}
	if plain.Metadata["source"] != "plain" {
		t.Errorf("a block without a verdict changed: %v", plain.Metadata)
	}

	q = &failingQuerier{}
	if err := RedactGuardVerdicts(context.Background(), q, []string{"work"}, plain, nil); err != nil || q.calls != 0 {
		t.Errorf("blocks without a verdict: err %v, %d statement(s), want none", err, q.calls)
	}
}

// TestRedactGuardVerdictsDropsALegacyDeferral (review B2 of #635, round 2):
// a guard_verdict_deferred that is no code — the backend's error text the
// first form of the verdict pass stored — leaves every write answer, with or
// without a match and without a statement; a code stays.
func TestRedactGuardVerdictsDropsALegacyDeferral(t *testing.T) {
	legacy := &Block{Metadata: map[string]any{"guard_verdict_deferred": `dream: guard verdict: Post "http://10.0.0.9:30000/v1/chat/completions": refused`, "source": "kept"}}
	code := &Block{Metadata: map[string]any{"guard_verdict_deferred": "backend"}}
	q := &failingQuerier{}
	if err := RedactGuardVerdicts(context.Background(), q, []string{"work"}, legacy, code); err != nil || q.calls != 0 {
		t.Fatalf("err %v, %d statement(s), want none", err, q.calls)
	}
	if _, has := legacy.Metadata["guard_verdict_deferred"]; has || legacy.Metadata["source"] != "kept" {
		t.Errorf("legacy deferral: %v, want the key dropped and the rest kept", legacy.Metadata)
	}
	if code.Metadata["guard_verdict_deferred"] != "backend" {
		t.Errorf("a code was dropped: %v", code.Metadata)
	}
}
