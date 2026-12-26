//go:build integration

// Issue #569: the web chat's write tools stage their writes; tags or metadata
// over a block's bounds are refused before a card is made. The other write
// paths are driven through the router (cmd/ctxd, TestBlockBoundsOnEveryWritePath).
//
//	go test -tags=integration ./internal/handler/ -run TestChatStageHoldsTheBlockBounds -count=1 -v
package handler

import (
	"context"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/chat"
	"github.com/GottZ/ctx/internal/store"
)

func TestChatStageHoldsTheBlockBounds(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := newSBFixture(t)
	k := f.key(t, false)
	ctx := store.WithBlockBounds(k.ctx, store.BlockBounds{TagsBytes: 100, MetadataBytes: 100})
	id := f.seed(t, "bounds chat seed", "seed")
	runner := &chatStageRunner{pool: f.pool, cfg: f.cfg, blocktypes: f.reg}
	long := strings.Repeat("m", 100)
	for _, c := range []struct {
		name     string
		tags     []string
		metadata map[string]any
		setting  string
	}{
		{"tags", []string{long}, nil, "writes.block_tags_max_bytes"},
		{"metadata", nil, map[string]any{"a": long}, "writes.block_metadata_max_bytes"},
		{"both within", []string{"a"}, map[string]any{"a": "b"}, ""},
	} {
		for tool, stage := range map[string]func() (*chat.StagedWrite, string, error){
			"ctx_store": func() (*chat.StagedWrite, string, error) {
				return runner.StageWrite(ctx, chat.StageLevel{}, "learnings", "bounds chat "+c.name, "x", c.tags, c.metadata)
			},
			"ctx_update": func() (*chat.StagedWrite, string, error) {
				return runner.StageUpdate(ctx, chat.StageLevel{}, id, nil, nil, nil, c.tags, c.metadata)
			},
		} {
			staged, reject, err := stage()
			if err != nil || (staged == nil) != (c.setting != "") || !strings.Contains(reject, c.setting) {
				t.Errorf("%s, %s: card %v, reject %q, err %v — want the refusal to name %q", tool, c.name, staged != nil, reject, err, c.setting)
			}
		}
	}
	var cards int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_pending_writes`).Scan(&cards); err != nil {
		t.Fatalf("cards: %v", err)
	}
	if cards != 2 {
		t.Errorf("%d cards, want the two within the bounds", cards)
	}
}
