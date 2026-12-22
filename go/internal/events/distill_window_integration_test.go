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

// distillWindowTicks runs one tick of the distiller over n chunks of 3 000
// runes, each of a block of its own, on a digest row of each window in turn,
// and returns the chunks and the calls every tick made. The source hands the
// batch out until its watermark has moved past it, once per tick.
func distillWindowTicks(t *testing.T, pool *pgxpool.Pool, n int, windows ...int) (items []distillsource.Item, calls [][]json.RawMessage) {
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
		bpool.SeedSnapshotForTest([]backends.Backend{{ID: "small", Name: "small", Host: be.srv.URL,
			Protocol: backends.ProtocolOpenAI, Model: "m", Trust: backends.TrustFull, Locality: backends.LocalityLAN,
			NumCtx: window, Enabled: true, Priority: 1, Roles: []string{backends.RoleDigest}}})
		a8Scheduler(pool, a8Config(), src, bpool).distillOnce(context.Background(), dfNoDemand)
		reqs, _ := be.seen()
		tick := make([]json.RawMessage, len(reqs))
		for i, r := range reqs {
			tick[i] = json.RawMessage(r)
		}
		calls = append(calls, tick)
	}
	return items, calls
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
	items, calls := distillWindowTicks(t, pool, 3, 1024, 2048, 393216)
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
	items, calls := distillWindowTicks(t, pool, 5, window)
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
