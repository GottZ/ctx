//go:build integration

package dream

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/testdb"
)

// The recurrence half of the write-gate parity matrix (the evaluation half
// and the reason for both: writegates_parity_test.go). DetectRecurrence runs
// for real — its Phase-1 SQL pairs the source with three partners that share
// a temporal value and the title shape — and the chatJSON seam answers each
// pair with a strength just below, on and just above the gate that verdict
// meets on the generating and on the decide path.

const (
	wgpScope = "wgparity-it"
	wgpSrcID = "019d0000-0000-7000-9000-0000000e0a01"
)

// wgpPartners are the three Phase-1 partners: below, on and above the gate.
var wgpPartners = []string{
	"019d0000-0000-7000-9000-0000000e0a02",
	"019d0000-0000-7000-9000-0000000e0a03",
	"019d0000-0000-7000-9000-0000000e0a04",
}

// wgpSeed writes the source and its partners with one shared temporal value.
func wgpSeed(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	at := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	ids := append([]string{wgpSrcID}, wgpPartners...)
	for i, id := range ids {
		title := "Weekly Sync Session Report"
		if i > 0 {
			title += " " + string(rune('A'+i-1))
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO context_blocks (id, category, title, content, scope, created_at, updated_at)
			 VALUES ($1::uuid, 'projects', $2, $3, $4, $5, $5)`,
			id, title, "content of "+title, wgpScope, at.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatalf("insert block %s: %v", id, err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO context_temporal (block_id, dimension, value, source_time) VALUES ($1::uuid, 'year', '2026', $2)`,
			id, at); err != nil {
			t.Fatalf("insert temporal %s: %v", id, err)
		}
	}
}

// wgpDetect runs DetectRecurrence once with answer naming the response for
// each partner, and renders what it returned.
func wgpDetect(t *testing.T, pool *pgxpool.Pool, mode string, answer func(partner int) *llm.ChatResponse) string {
	t.Helper()
	resetDecideIncapable()
	mockChatJSON(t, func(_ context.Context, _, _, _ string, _ *bool, _, user string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		for i, id := range wgpPartners {
			if strings.Contains(user, "block_b: id="+id) {
				return answer(i), nil
			}
		}
		return nil, fmt.Errorf("unexpected recurrence pair: %.80q", user)
	})
	r := newTestRouter()
	r.DecideMode = mode
	source := BlockInfo{ID: wgpSrcID, Title: "Weekly Sync Session Report", Content: "content", Scope: wgpScope,
		UpdatedAt: time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)}
	links, err := DetectRecurrence(context.Background(), pool, r, DreamOptions(), source)
	if err != nil {
		return "error: " + err.Error()
	}
	parts := make([]string, 0, len(links))
	for _, l := range links {
		idx := -1
		for i, id := range wgpPartners {
			if l.TargetID == id {
				idx = i
			}
		}
		parts = append(parts, fmt.Sprintf("p%d %s %s", idx, l.Relationship, strconv.FormatFloat(l.Confidence, 'g', -1, 64)))
	}
	sort.Strings(parts)
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ", ")
}

// wgpGenerated answers partner i with a generated verdict at values[i].
func wgpGenerated(verdict string, values [3]string) func(int) *llm.ChatResponse {
	return func(i int) *llm.ChatResponse {
		return &llm.ChatResponse{Message: llm.Message{Role: "assistant",
			Content: `{"verdict":"` + verdict + `","pattern":"parallel","confidence":` + values[i] + `}`}}
	}
}

// wgpDecided answers partner i with a decision whose label carries values[i]
// and none the rest (A = recurrent, B = supersedes, C = none).
func wgpDecided(label string, values [3]float64) func(int) *llm.ChatResponse {
	return func(i int) *llm.ChatResponse {
		return decideResp(map[string]float64{label: values[i], "C": 1 - values[i]})
	}
}

// parityRecurrenceGolden is the matrix as the code before the gate settings
// answered it (p0 below, p1 on, p2 above the gate).
const parityRecurrenceGolden = `generated recurrent  0.79/0.8/0.81 -> p1 recurrent 0.8, p2 recurrent 0.81
generated supersedes 0.69/0.7/0.71 -> p1 supersedes 0.7, p2 supersedes 0.71
decided   recurrent  0.49/0.5/0.51 -> p1 recurrent 0.5, p2 recurrent 0.51
decided   supersedes 0.69/0.7/0.71 -> p1 supersedes 0.7, p2 supersedes 0.71
`

// TestWriteGateParity_Recurrence pins the recurrence half of the matrix:
// generated verdicts (recurrent 0.8, supersedes 0.7) and decided verdicts
// (recurrent on 1 − P(none) at 0.5, supersedes on P(supersedes) at 0.7).
func TestWriteGateParity_Recurrence(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	wgpSeed(t, pool)

	rows := []struct {
		name   string
		mode   string
		answer func(int) *llm.ChatResponse
	}{
		{"generated recurrent  0.79/0.8/0.81", DecideModeOff, wgpGenerated("recurrent", [3]string{"0.79", "0.8", "0.81"})},
		{"generated supersedes 0.69/0.7/0.71", DecideModeOff, wgpGenerated("supersedes", [3]string{"0.69", "0.7", "0.71"})},
		{"decided   recurrent  0.49/0.5/0.51", DecideModeAll, wgpDecided("A", [3]float64{0.49, 0.5, 0.51})},
		{"decided   supersedes 0.69/0.7/0.71", DecideModeAll, wgpDecided("B", [3]float64{0.69, 0.7, 0.71})},
	}
	var b strings.Builder
	for _, row := range rows {
		fmt.Fprintf(&b, "%s -> %s\n", row.name, wgpDetect(t, pool, row.mode, row.answer))
	}
	if got := b.String(); got != parityRecurrenceGolden {
		t.Fatalf("write-gate parity moved — got:\n%s\nwant:\n%s", got, parityRecurrenceGolden)
	}
}
