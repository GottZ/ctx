//go:build integration

package events

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/distillsource"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/testdb"
)

// distillWindowItems are n chunks of 3 000 runes, each of a block of its own.
func distillWindowItems(t *testing.T, pool *pgxpool.Pool, n int) (items []distillsource.Item) {
	t.Helper()
	for i, id := range arcEVDistillBlocks(t, pool, n) {
		items = append(items, distillsource.Item{
			Text:        fmt.Sprintf("[%d] %s", i, strings.Repeat(a8Body+" ", 3000/len([]rune(a8Body)))),
			Attrs:       []promptguard.Attr{{Name: "block", Value: id}, {Name: "chunk", Value: "1"}},
			Origin:      distillsource.Origin{BlockID: id, ChunkIndex: 1, Role: "user"},
			Sensitivity: backends.SensCredentials,
			Untrusted:   true,
		})
	}
	return items
}

// distillWindowTicks runs one tick of the distiller over items on a digest row
// of each window in turn (picks: the prompt variants it picks), and returns
// the calls every tick made. The source hands the batch out until its
// watermark has moved past it, once per tick.
func distillWindowTicks(t *testing.T, pool *pgxpool.Pool, items []distillsource.Item, picks map[string]string, windows ...int) (calls [][]json.RawMessage) {
	t.Helper()
	for _, window := range windows {
		served := false
		src := &fakeDistillSource{
			sessions: []distillsource.Ref{{Session: dfRoot, Watermark: 100}},
			head:     map[string]int64{dfRoot: 100},
			hasNew:   map[string]bool{dfRoot: true},
			readFn: func(after int64) (distillsource.Batch, error) {
				if served || after >= 100 {
					return distillsource.Batch{Watermark: after, Complete: true}, nil
				}
				served = true
				return distillsource.Batch{Items: items, Watermark: 100, Complete: true}, nil
			},
		}
		be := newArcEVBackend(t, func(string, string) string { return `{"insights":[]}` })
		bpool := backends.NewPool(nil, nil)
		row := dvRow("row", be.srv.URL, 1, picks)
		row.NumCtx = window
		bpool.SeedSnapshotForTest([]backends.Backend{row})
		a8Scheduler(pool, a8Config(), src, bpool).distillOnce(context.Background(), dfNoDemand)
		reqs, _ := be.seen()
		tick := make([]json.RawMessage, len(reqs))
		for i, r := range reqs {
			tick[i] = json.RawMessage(r)
		}
		calls = append(calls, tick)
	}
	return calls
}

// TestDistillRunWaitsForAWindowThatHoldsAChunk (#745): a digest row whose
// window has no room for a chunk beside the system prompt, or only for a part
// of one, gets no call, and nothing is booked: no chunk is marked seen, the
// watermark stays, and the tick after it on a row that holds them sends every
// chunk whole. Booked as processed, what was not shown would never have come
// back.
//
//	go test -tags=integration -p 1 ./internal/events/ -run TestDistillRunWaitsForAWindowThatHoldsAChunk -count=1 -v
func TestDistillRunWaitsForAWindowThatHoldsAChunk(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	items := distillWindowItems(t, pool, 3)
	calls := distillWindowTicks(t, pool, items, nil, 1024, 2048, 393216)
	if _, user, _, rep, err := distillBuildPromptWith(items[:1], distillSystemPrompt, distillSizingNonce, promptguard.RuneBudget(2048)); err != nil || !rep.Cut() || user == "" {
		t.Fatalf("premise: 2 048 tokens hold a part of a chunk (report %+v, err %v)", rep, err)
	}
	if len(calls[0]) != 0 || len(calls[1]) != 0 {
		t.Fatalf("%d and %d calls on windows of 1 024 and 2 048 tokens, want none", len(calls[0]), len(calls[1]))
	}
	var skip string
	var wm int64
	if err := pool.QueryRow(context.Background(), `SELECT COALESCE(skip_reason, ''), COALESCE(watermark_to, 0)
		FROM distill_run ORDER BY started_at LIMIT 1`).Scan(&skip, &wm); err != nil || skip != distillSkipBudget || wm != 0 {
		t.Errorf("the first run: skip_reason %q, watermark %d (%v); want %q and none", skip, wm, err, distillSkipBudget)
	}
	sent := ""
	for _, raw := range calls[2] {
		var body struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		if err := json.Unmarshal(raw, &body); err != nil || len(body.Messages) != 2 {
			t.Fatal(err)
		}
		sent += body.Messages[1].Content
	}
	for _, it := range items {
		if !strings.Contains(sent, it.Text) {
			t.Errorf("chunk of block %s is in no call of the tick that could hold it", it.Origin.BlockID)
		}
	}
}

// TestDistillRunWaitsForAWindowThatHoldsTheRowsVariant (#745): a row that
// picks the longer variant of the prompt is held to that one. On a window
// where the body still shows a chunk whole and the variant does not, nothing
// is sent and nothing booked. Sent, the chunk went out cut and was booked as
// processed.
//
//	go test -tags=integration -p 1 ./internal/events/ -run TestDistillRunWaitsForAWindowThatHoldsTheRowsVariant -count=1 -v
func TestDistillRunWaitsForAWindowThatHoldsTheRowsVariant(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	items := distillWindowItems(t, pool, 1)
	window := 0
	for w := 2000; w < 6000 && window == 0; w++ {
		if b := promptguard.RuneBudget(w); !distillCuts(items, distillSystemPrompt, b) && distillCuts(items, distillVariants["source-language"], b) {
			window = w
		}
	}
	if window == 0 {
		t.Fatal("premise: no window holds the body's prompt and not the variant's")
	}
	calls := distillWindowTicks(t, pool, items, map[string]string{promptDistill.ID: "source-language"}, window, 393216)
	if len(calls[0]) != 0 || len(calls[1]) != 1 {
		t.Errorf("%d calls on %d tokens and %d on a large row; want the chunk to wait for the second", len(calls[0]), window, len(calls[1]))
	}
}

// TestDistillRunSizesItsCallsToTheWindow (#745): on a digest row of 8 192
// tokens a batch of five chunks of 3 000 runes goes out in as many calls as
// it takes to show every chunk whole, each within the window. Base: one call
// of all five, 18 900 runes against the 14 745 the window holds.
//
//	go test -tags=integration -p 1 ./internal/events/ -run TestDistillRunSizesItsCallsToTheWindow -count=1 -v
func TestDistillRunSizesItsCallsToTheWindow(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	const window = 8192
	pool := testdb.SetupTestDB(t)
	items := distillWindowItems(t, pool, 5)
	calls := distillWindowTicks(t, pool, items, nil, window)
	reqs := calls[0]
	if len(reqs) < 2 {
		t.Fatalf("%d calls, want the batch split over more than one", len(reqs))
	}
	shown := map[string]int{}
	for i, raw := range reqs {
		var body struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		if err := json.Unmarshal(raw, &body); err != nil || len(body.Messages) != 2 {
			t.Fatalf("call %d: %v", i, err)
		}
		sys, usr := body.Messages[0].Content, body.Messages[1].Content
		if n := utf8.RuneCountInString(sys) + utf8.RuneCountInString(usr); n > promptguard.RuneBudget(window) {
			t.Errorf("call %d: %d runes on the wire, the window holds %d", i, n, promptguard.RuneBudget(window))
		}
		for _, it := range items {
			if strings.Contains(usr, it.Text) {
				shown[it.Origin.BlockID]++
			}
		}
	}
	for _, it := range items {
		if shown[it.Origin.BlockID] != 1 {
			t.Errorf("chunk of block %s shown whole in %d calls, want 1: a chunk left out is booked and never comes back", it.Origin.BlockID, shown[it.Origin.BlockID])
		}
	}
}
