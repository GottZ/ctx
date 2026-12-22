//go:build integration

package events

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/distillsource"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/testdb"
)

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
	const window, chunks = 8192, 5
	pool := testdb.SetupTestDB(t)
	items := make([]distillsource.Item, 0, chunks)
	for i, id := range arcEVDistillBlocks(t, pool, chunks) {
		items = append(items, distillsource.Item{
			Text:        fmt.Sprintf("[%d] %s", i, strings.Repeat(a8Body+" ", 3000/len([]rune(a8Body)))),
			Attrs:       []promptguard.Attr{{Name: "block", Value: id}, {Name: "chunk", Value: "1"}},
			Origin:      distillsource.Origin{BlockID: id, ChunkIndex: 1, Role: "user"},
			Sensitivity: backends.SensCredentials,
			Untrusted:   true,
		})
	}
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
