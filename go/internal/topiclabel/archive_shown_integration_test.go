//go:build integration

package topiclabel

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/testdb"
)

//	go test -tags=integration -p 1 ./internal/topiclabel/ -run TestArchivePipelineClusterLabelNamesTheBlocksItShows -count=1 -v

// TestArchivePipelineClusterLabelNamesTheBlocksItShows (#716 round 2, P6;
// the bot and the reviewer's H-2): the prompt shows at most PromptMaxTitles
// titles of the core (loadCore). The archive row names exactly the blocks
// whose titles the prompt shows, not the whole core: a block the prompt
// leaves out neither ties the row to it (a filtered purge of it would take
// the row) nor drops the row when it is deleted before the insert. The
// llmlog row keeps the whole core (ctx-armcost joins a call to its topic by
// it).
func TestArchivePipelineClusterLabelNamesTheBlocksItShows(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	const scopeA = "arch-tl-s1"
	tenantA := arcTLTenant(t, pool, "arch-tl-s", scopeA)
	titles := map[string]string{}
	var core []string
	for _, title := range []string{"RRF Fusion Gewichte", "Rangfusion Messreihe", "Fusionsschwelle Nachtlauf"} {
		id := arcTLBlock(t, pool, scopeA, title, backends.SensInternal, "retrieval")
		titles[id] = title
		core = append(core, id)
	}
	slices.Sort(core) // the stored core is sorted by id
	w6Topic(t, pool, scopeA, core)

	be := newArcTLBackend(t)
	rec := arcTLRecorder(t, pool, arcTLPolicy(backends.SensPersonal, tenantA))
	d := arcTLDeps(pool, be.srv.URL)
	d.Cfg.PromptMaxTitles = 2
	st := Run(ctx, d, []string{scopeA})
	arcTLSettle(t, pool, rec)

	sent := be.received()
	if len(sent) != 1 || st.Labeled != 1 {
		t.Fatalf("backend calls %d, labeled %d (stats %+v), want 1/1", len(sent), st.Labeled, st)
	}
	var wire struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(sent[0], &wire); err != nil || len(wire.Messages) != 2 {
		t.Fatalf("request: %v", err)
	}
	var shown []string
	for _, id := range core {
		if strings.Contains(wire.Messages[1].Content, titles[id]) {
			shown = append(shown, id)
		}
	}
	if len(shown) != 2 {
		t.Fatalf("premise: the prompt shows %d of the 3 titles, want 2", len(shown))
	}
	got := arcTLRows(t, pool)
	if len(got) != 1 {
		t.Fatalf("archive rows = %d, want 1 (recorder %+v)", len(got), rec.Stats())
	}
	if !slices.Equal(arcTLSorted(got[0].blockIDs), shown) {
		t.Errorf("block_ids %v, want the shown blocks %v (core %v)", got[0].blockIDs, shown, core)
	}
	var logBlocks []string
	if err := pool.QueryRow(ctx, `SELECT coalesce(block_ids, '{}'::uuid[])::text[] FROM context_llm_log
		  WHERE pipeline = $1 AND metadata->>'call_id' = $2`, Pipeline, got[0].callID).Scan(&logBlocks); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(arcTLSorted(logBlocks), core) {
		t.Errorf("llmlog block_ids %v, want the whole core %v", logBlocks, core)
	}
}
