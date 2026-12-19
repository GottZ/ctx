//go:build integration

package events

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/distillsource"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

//	go test -tags=integration -p 1 ./internal/events/ -run TestArchivePipelineDistillNamesEveryBlockItsInputsHold -count=1 -v

// TestArchivePipelineDistillNamesEveryBlockItsInputsHold (#716 round 2, the
// class sweep of P6; the bot's "additional comment" on distill_extract.go):
// a distill call's inputs are its whole group of items, so that the builder
// renders the prompt again; the prompt budget can leave a block's items out
// of every rendering. The row names every block whose text its inputs hold,
// not only the shown ones: a hard delete of a left-out block takes the row,
// which holds that block's text. The llmlog row stays the egress trace and
// names the shown blocks.
func TestArchivePipelineDistillNamesEveryBlockItsInputsHold(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	ids := arcEVDistillBlocks(t, pool, 4)

	// Four items of about 12 000 runes each against the 24 000 of
	// promptguard.BudgetDistill: Assemble keeps the first, cuts the second
	// and drops the last two (the last part goes first). V24 keeps a group of
	// prose inside the budget (5 × 4 000 by default fits); a real group gets
	// here when its rows grow as their marker tokens are neutralised, and this
	// source hands one out directly.
	long := strings.Repeat(a8Body, 12000/len([]rune(a8Body))+1)
	served := false
	src := &fakeDistillSource{
		sessions: []distillsource.Ref{{Session: dfRoot, Watermark: 100}},
		head:     map[string]int64{dfRoot: 100},
		hasNew:   map[string]bool{dfRoot: true},
		readFn: func(after int64) (distillsource.Batch, error) {
			if served {
				return distillsource.Batch{Watermark: after, Complete: true}, nil
			}
			served = true
			items := make([]distillsource.Item, 0, len(ids))
			for i, id := range ids {
				items = append(items, distillsource.Item{
					Text:        fmt.Sprintf("[%d] %s", i, long),
					Attrs:       []promptguard.Attr{{Name: "block", Value: id}, {Name: "chunk", Value: "1"}},
					Origin:      distillsource.Origin{BlockID: id, ChunkIndex: 1, Role: "user"},
					Sensitivity: backends.SensCredentials,
					Untrusted:   true,
				})
			}
			return distillsource.Batch{Items: items, Watermark: 100, Complete: true}, nil
		},
	}
	be := newArcEVBackend(t, func(sys, usr string) string {
		a, _ := a8AnswerFromPrompt(a8Request{System: sys, User: usr})
		return a
	})
	s := a8Scheduler(pool, a8Config(), src, a8Pool(be.srv.URL))
	rec := arcEVRecorder(t, pool, arcEVPolicy(distillPipeline, backends.SensCredentials, store.DefaultTenantID))

	s.distillOnce(ctx, dfNoDemand)
	arcEVSettle(t, pool, rec)

	if sent, _ := be.seen(); len(sent) != 1 {
		t.Fatalf("backend calls %d, want 1", len(sent))
	}
	got := arcEVRows(t, pool)
	if len(got) != 1 {
		t.Fatalf("archive rows = %d, want 1 (recorder %+v)", len(got), rec.Stats())
	}
	a := got[0]
	var in distillInputs
	if err := json.Unmarshal(arcEVUnz(t, a.inZ), &in); err != nil {
		t.Fatalf("inputs: %v", err)
	}
	var held []string
	for _, it := range in.Items {
		held = append(held, it.Origin.BlockID)
	}
	shown := map[string]bool{}
	for _, body := range append([]string{distillSystemPrompt}, variantBodies()...) {
		_, _, sh, _, err := distillBuildPromptWith(in.Items, body, a.nonces[0])
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range sh.blockIDs {
			shown[id] = true
		}
	}
	if len(shown) == len(ids) {
		t.Fatalf("premise: every rendering shows all %d blocks; the budget left none out", len(ids))
	}
	if !slices.Equal(arcEVSorted(a.blockIDs), arcEVSorted(held)) {
		t.Errorf("block_ids %v, want every block the inputs hold %v (shown: %v)", a.blockIDs, held, shown)
	}
	logIDs := arcEVLogBlocks(t, pool, distillPipeline, a.callID)
	for _, id := range logIDs {
		if !shown[id] {
			t.Errorf("llmlog block_ids %v name %s, which no rendering shows", logIDs, id)
		}
	}
}

// variantBodies are the system prompt bodies of distill's variants.
func variantBodies() []string {
	out := make([]string, 0, len(distillVariants))
	for _, body := range distillVariants {
		out = append(out, body)
	}
	return out
}
