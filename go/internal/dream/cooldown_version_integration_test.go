//go:build integration

// Issue #452, the dream's cooldown: SetDreamCooldown and
// SetDreamCooldownMinutes say when a block is worth another dream after a
// cycle over its text. A new title or content was in no cycle, so the wait of
// the text it replaced must not hold it back — neither a stamp that stands
// when the text is written, nor one a cycle over the old text writes
// afterwards.
//
// The tests observe what the next pick hands out (dream.PickBlock), next to
// the counters of the row. Rig and window: links_version_integration_test.go.
package dream_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// pick is the next worker's pick in the rig's scope; nil when nothing is due.
func (rig *lvRig) pick(t *testing.T) *dream.BlockInfo {
	t.Helper()
	b, err := dream.PickBlock(context.Background(), rig.pool, rig.set.DreamLinkableTypes(), []string{lvScope}, time.Minute)
	if err != nil {
		t.Fatalf("pick: %v", err)
	}
	return b
}

// TestDreamCooldownEndsWithTheText: a cycle that found nothing parks the block
// for weeks. A write that changes the title or the content makes it due again,
// a write of the tags does not. The count of its completed cycles stays: it is
// the block's, and the next cycle goes on from it.
func TestDreamCooldownEndsWithTheText(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, rig *lvRig)
		due   bool
	}{
		{"content update", func(t *testing.T, rig *lvRig) {
			rig.update(t, rig.source, store.UpdateBlockData{Content: lvStr(lvNewText)})
		}, true},
		{"title update", func(t *testing.T, rig *lvRig) {
			rig.update(t, rig.source, store.UpdateBlockData{Title: lvStr(lvNewTitle)})
		}, true},
		{"content edits", func(t *testing.T, rig *lvRig) {
			rig.update(t, rig.source, store.UpdateBlockData{Edits: []store.ContentEdit{{Old: "Fridays", New: lvStr("Sundays")}}})
		}, true},
		{"upsert of a new content", func(t *testing.T, rig *lvRig) {
			if _, err := store.UpsertBlock(context.Background(), rig.pool, "decisions", "Harbour crane schedule v2", lvNewText,
				nil, nil, lvScope, true, store.SensitivityWrite{Value: backends.SensInternal, Manual: true}, ""); err != nil {
				t.Fatalf("upsert: %v", err)
			}
		}, true},
		{"tags only", func(t *testing.T, rig *lvRig) {
			rig.update(t, rig.source, store.UpdateBlockData{Tags: []string{"field-work"}})
		}, false},
		{"upsert of the same content", func(t *testing.T, rig *lvRig) {
			if _, err := store.UpsertBlock(context.Background(), rig.pool, "decisions", "Harbour crane schedule v2", "The crane runs on Fridays.",
				[]string{"field-work"}, nil, lvScope, true, store.SensitivityWrite{Value: backends.SensInternal, Manual: true}, ""); err != nil {
				t.Fatalf("upsert: %v", err)
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newLVRig(t)
			rig.evalSays() // nothing relates: the inert back-off
			if c := rig.start().wait(t); c.err != nil {
				t.Fatalf("cycle: %v", c.err)
			}
			if b := rig.booking(t); b.evalCount != 1 || !b.inert || b.cooldown < 24*time.Hour {
				t.Fatalf("precondition: the source is booked %+v, want the inert back-off", b)
			}
			if b := rig.pick(t); b != nil {
				t.Fatalf("precondition: %q is due right after its cycle", b.Title)
			}

			tc.write(t, rig)

			b := rig.booking(t)
			if due := b.cooldown == 0; due != tc.due {
				t.Errorf("after the write the cooldown runs for %s, want due now: %v", b.cooldown, tc.due)
			}
			if b.evalCount != 1 || !b.checked {
				t.Errorf("after the write the source is booked %+v, want its completed cycle still counted", b)
			}
			switch p := rig.pick(t); {
			case tc.due && (p == nil || p.ID != rig.source):
				t.Errorf("the next pick is %+v, want the rewritten block", p)
			case !tc.due && p != nil:
				t.Errorf("the next pick is %q, want none: title and content are unchanged", p.Title)
			}
		})
	}
}

// TestDreamCooldownKeepsTheQueueOrder: a rewritten block is due, but it takes
// its place among the due blocks by its last cycle, behind one whose last
// cycle is longer ago.
func TestDreamCooldownKeepsTheQueueOrder(t *testing.T) {
	rig := newLVRig(t)
	rig.exec(t, `UPDATE context_blocks SET dream_checked_at = now() - interval '2 hours', dream_cooldown_until = now() - interval '1 hour' WHERE id = $1`, rig.other)
	rig.exec(t, `UPDATE context_blocks SET dream_checked_at = now() - interval '1 hour', dream_cooldown_until = now() + interval '20 days' WHERE id = $1`, rig.source)
	rig.update(t, rig.source, store.UpdateBlockData{Content: lvStr(lvNewText)})
	for i, want := range []string{rig.other, rig.source} {
		if b := rig.pick(t); b == nil || b.ID != want {
			t.Errorf("pick %d is %+v, want block %s", i+1, b, want)
		}
	}
}

// TestDreamCooldownWithoutAWindowCountsNoEvaluation (#745): where no window of
// the dream rows holds the eval prompt and the pipeline's ceiling does, no
// evaluation took place and none is counted: the block waits the first step
// of the back-off curve, is not marked inert, and is evaluated once a row
// holds it. Booked inert, each such cycle pushed it a step up the curve, and
// it waited for weeks after the row was there.
func TestDreamCooldownWithoutAWindowCountsNoEvaluation(t *testing.T) {
	rig := newLVRig(t)
	rig.evalSays()
	window := func(tokens int) {
		rows := rig.router.Pool.Snapshot()
		for i := range rows {
			rows[i].NumCtx = tokens
		}
		rig.router.Pool.SeedSnapshotForTest(rows)
	}
	window(1024)
	if c := rig.start().wait(t); !errors.Is(c.err, dream.ErrEvalNoWindow) {
		t.Fatalf("cycle on 1 024 tokens: %v, want ErrEvalNoWindow", c.err)
	}
	if b := rig.booking(t); b.evalCount != 0 || b.inert || b.cooldown < time.Hour || b.cooldown > 24*time.Hour {
		t.Errorf("the source is booked %+v, want no evaluation, no inert mark, the first step of the curve", b)
	}
	rig.exec(t, `UPDATE context_blocks SET dream_cooldown_until = NULL WHERE id = $1`, rig.source)
	window(393216)
	if c := rig.start().wait(t); c.err != nil {
		t.Fatalf("cycle on a large row: %v", c.err)
	}
	if b := rig.booking(t); b.evalCount != 1 {
		t.Errorf("the source is booked %+v, want its first evaluation", b)
	}
}

// TestDreamCooldownOfAReplacedTextIsNotBooked: the source's text is replaced
// while the eval runs. However the cycle ends, its cooldown is about the text
// it picked: the new text is due at once, without a completed eval to its
// name. The cycle does leave its time on the block (dream_checked_at), so a
// block that is rewritten during every cycle does not stay first in the queue.
func TestDreamCooldownOfAReplacedTextIsNotBooked(t *testing.T) {
	for _, tc := range []struct {
		name string
		eval func(rig *lvRig)
	}{
		{"nothing relates", func(rig *lvRig) { rig.evalSays() }},
		{"links found", func(rig *lvRig) { rig.evalSays(dream.Link{TargetID: rig.other, Relationship: "topical"}) }},
		{"eval failed", func(rig *lvRig) {
			rig.answer(crEvalMarker, func() (string, error) { return "", errors.New("lv: scripted eval failure") })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newLVRig(t)
			tc.eval(rig)
			rig.during(t, crEvalMarker, func() { rig.update(t, rig.source, store.UpdateBlockData{Content: lvStr(lvNewText)}) })

			b := rig.booking(t)
			if b.evalCount != 0 || b.inert || b.cooldown != 0 {
				t.Errorf("the source is booked %+v for the text the cycle picked, want its new text due now with no completed eval", b)
			}
			if !b.checked {
				t.Errorf("dream_checked_at is NULL: a block rewritten during each of its cycles stays first in the queue")
			}
			if p := rig.pick(t); p == nil || p.ID != rig.source || p.Content != lvNewText {
				t.Errorf("the next pick is %+v, want the source with its new text", p)
			}
		})
	}
}

// TestDreamCooldownLeavesTheNextClaimAlone: the text was replaced and another
// worker picked it before the cycle over the old text ended. That cycle's
// booking must not replace the worker's claim, or a third worker takes the
// same block. Nor may it move dream_checked_at: the restamp of the cooldowns
// reads the time between the two as the claim's kind.
func TestDreamCooldownLeavesTheNextClaimAlone(t *testing.T) {
	rig := newLVRig(t)
	rig.answer(crEvalMarker, func() (string, error) { return "", errors.New("lv: scripted eval failure") })
	rig.during(t, crEvalMarker, func() {
		rig.update(t, rig.source, store.UpdateBlockData{Content: lvStr(lvNewText)})
		b, err := dream.PickBlock(context.Background(), rig.pool, rig.set.DreamLinkableTypes(), []string{lvScope}, 3*time.Hour)
		if err != nil || b == nil || b.ID != rig.source {
			t.Fatalf("the second worker's pick is %+v (%v), want the rewritten source", b, err)
		}
	})
	if b := rig.booking(t); b.cooldown < 2*time.Hour {
		t.Errorf("the second worker's claim of 3h has %s left: the cycle over the old text wrote its own cooldown over it", b.cooldown)
	}
	if b := rig.booking(t); b.checked {
		t.Error("the cycle over the old text stamped dream_checked_at over the second worker's claim")
	}
}

// TestDreamCooldownRestampLeavesAReplacedTextDue: the operator's restamp of
// all cooldowns read the block while a write of a new text held its row. It
// waits for the write, and the cooldown the write cleared stays cleared.
func TestDreamCooldownRestampLeavesAReplacedTextDue(t *testing.T) {
	rig := newLVRig(t)
	rig.evalSays()
	if c := rig.start().wait(t); c.err != nil {
		t.Fatalf("cycle: %v", c.err)
	}
	held, hold := testdb.HoldCommitPool(t, rig.dsn, func(sql string) bool { return strings.Contains(sql, "UPDATE context_blocks SET") })
	writer := make(chan error, 1)
	go func() {
		_, _, err := store.UpdateBlock(context.Background(), held, rig.source, store.UpdateBlockData{Content: lvStr(lvNewText)}, []string{lvScope})
		writer <- err
	}()
	pid := hold.Wait(t)
	restamped, done := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(done)
		_, _, err := dream.RestampBackoff(context.Background(), rig.pool, []string{lvScope}, rig.set.DreamLinkableTypes(), lvBackoff, dream.ClaimTTL(0))
		restamped <- err
	}()
	testdb.WaitBlockedBy(t, rig.pool, pid, done, "the restamp", "")
	hold.Release()
	if err := <-writer; err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := <-restamped; err != nil {
		t.Fatalf("restamp: %v", err)
	}
	if b := rig.booking(t); b.cooldown != 0 {
		t.Errorf("the restamp gave the rewritten block a cooldown of %s, want it due", b.cooldown)
	}
}

// TestDreamCooldownRestampLeavesALaterClaimAlone: the restamp read a block
// whose cooldown had expired while a worker's claim of it was in flight. It
// waits for the row and must leave the claim: replaced by a stamp in the past,
// the claim would hand the block to a second worker.
func TestDreamCooldownRestampLeavesALaterClaimAlone(t *testing.T) {
	rig := newLVRig(t)
	rig.exec(t, `UPDATE context_blocks SET dream_eval_count = 1, dream_checked_at = now() - interval '30 days', dream_cooldown_until = now() - interval '9 days' WHERE id = $1`, rig.source)
	ctx := context.Background()
	// PickBlock claims in a statement of its own, which no test can hold; the
	// claim is its assignment.
	tx, err := rig.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE context_blocks SET dream_cooldown_until = now() + interval '3 hours' WHERE id = $1`, rig.source); err != nil {
		t.Fatalf("claim: %v", err)
	}
	restamped, done := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(done)
		_, _, err := dream.RestampBackoff(ctx, rig.pool, []string{lvScope}, rig.set.DreamLinkableTypes(), lvBackoff, dream.ClaimTTL(0))
		restamped <- err
	}()
	testdb.WaitBlockedBy(t, rig.pool, tx.Conn().PgConn().PID(), done, "the restamp", "")
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit claim: %v", err)
	}
	if err := <-restamped; err != nil {
		t.Fatalf("restamp: %v", err)
	}
	if b := rig.booking(t); b.cooldown < 2*time.Hour {
		t.Errorf("the claim of 3h has %s left after the restamp", b.cooldown)
	}
}
