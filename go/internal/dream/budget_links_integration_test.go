//go:build integration

// A candidate the eval's budget pass leaves out of the prompt (#733) was not
// evaluated: the model never saw it, and its answer is filtered to the
// candidates the prompt shows. Its existing link is therefore no stale link.
// WriteLinks replaces per call (replaceStaleLinks deletes every unpinned link
// of the source whose target is not in the batch and reverts the snapshot of
// a deleted supersedes target), so a cycle that wrote anything used to delete
// the links to the candidates the budget left out together with the ones the
// model saw and did not name (review of PR #743). This file pins what a full
// cycle leaves behind through the production path: pick, candidate search,
// eval with its budget pass, one WriteLinks call; only the chat wire is the
// seam.
package dream_test

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	blSrcID   = "019d0000-0000-7000-9000-000000001c00"
	blScope   = "budgetlinks-it"
	blKeyword = "budgetlinks"
)

// blCandIDs are MaxCandidatesPerKeyword candidates: the one keyword's search
// returns all of them (vector arm at cosine 1.0, the source at cosine 0).
var blCandIDs = []string{
	"019d0000-0000-7000-9000-000000001c01",
	"019d0000-0000-7000-9000-000000001c02",
	"019d0000-0000-7000-9000-000000001c03",
	"019d0000-0000-7000-9000-000000001c04",
	"019d0000-0000-7000-9000-000000001c05",
}

var blShownRE = regexp.MustCompile(`<block id="([0-9a-f-]{36})"`)

// blOrthogonal is a vector at cosine 0 to crVec: the source ranks last in the
// vector arm of its own keyword search, so the arm's MaxCandidatesPerKeyword
// hits are the candidates.
func blOrthogonal() pgvec.Vector {
	v := make([]float32, crEmbedDim)
	for i := range v {
		v[i] = 0.02
		if i%2 == 1 {
			v[i] = -0.02
		}
	}
	return pgvec.NewVector(v)
}

// blInsert writes a block whose title, category and content are quotes: six
// runes each in the eval prompt, so five candidates at the caps do not fit
// one prompt beside the source and the budget pass leaves the last out.
func blInsert(t *testing.T, pool *pgxpool.Pool, id string, vec pgvec.Vector, pickable bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	day := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	cooldown := "NULL"
	if !pickable {
		cooldown = "now() + interval '30 days'"
	}
	var keywords []string
	if pickable {
		keywords = []string{blKeyword}
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_blocks (id, category, title, content, scope, created_at, updated_at,
		                            embedding, dream_keywords, dream_cooldown_until, sensitivity)
		 VALUES ($1::uuid, $2, $3, $4, $5, $6, $6, $7, $8::text[], `+cooldown+`, 'internal')`,
		id, strings.Repeat(`"`, 100), strings.Repeat(`"`, 496)+id[len(id)-4:], strings.Repeat(`"`, 1200),
		blScope, day, vec, keywords); err != nil {
		t.Fatalf("insert block %s: %v", id, err)
	}
}

// TestRunDreamCycle_BudgetLeftOutCandidatesKeepTheirLinks_DB: the source
// holds an unpinned supersedes link to every candidate, each candidate
// retired as its snapshot. The eval prompt shows a prefix of the candidates;
// the model names the first. After the cycle:
//   - the named candidate's link is the cycle's topical link;
//   - a shown candidate the model did not name lost its link and its
//     snapshot (the replace semantics: it was evaluated);
//   - a candidate the budget left out keeps its link as it was, and stays
//     the source's snapshot: it was not evaluated.
//
// Base (15971435): the left-out candidates' links were deleted and their
// snapshots reverted.
func TestRunDreamCycle_BudgetLeftOutCandidatesKeepTheirLinks_DB(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	blInsert(t, pool, blSrcID, blOrthogonal(), true)
	for _, id := range blCandIDs {
		blInsert(t, pool, id, crVec(), false)
		if _, err := pool.Exec(ctx,
			`INSERT INTO context_dream_links (source_block_id, target_block_id, relationship, confidence, raw_confidence, scope)
			 VALUES ($1::uuid, $2::uuid, 'supersedes', 0.9, 0.9, $3)`, blSrcID, id, blScope); err != nil {
			t.Fatalf("seed link to %s: %v", id, err)
		}
		if _, err := pool.Exec(ctx,
			`UPDATE context_blocks SET lifecycle_state = 'snapshot', superseded_by = $2::uuid WHERE id = $1::uuid`,
			id, blSrcID); err != nil {
			t.Fatalf("retire %s: %v", id, err)
		}
	}

	backend := crBackend()
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_embed_cache (text_hash, model, embedding, text_preview) VALUES ($1, $2, $3, $4)`,
		embedcache.HashKey(embed.PrefixQuery, embed.PrefixQuery.Builtin(), blKeyword),
		backend.ModelFor(backends.RoleEmbed).Model, crVec(), blKeyword); err != nil {
		t.Fatalf("seed keyword embed cache: %v", err)
	}
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{backend})
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	if reg.Health() != blocktype.HealthOK {
		t.Fatalf("registry boot degraded: %s", reg.Health())
	}
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	r := &dream.Router{Pool: p, Blocktypes: reg, Admit: llm.Admission{Admitter: d, Class: dispatch.ClassBackground}}

	var mu sync.Mutex
	var shown []string
	evalCalls := 0
	swapChatJSON(t, func(_ context.Context, _, _, _ string, _ *bool, systemPrompt, userPrompt string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		if !strings.Contains(systemPrompt, crEvalMarker) {
			return &llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: crBenign}}, nil
		}
		mu.Lock()
		defer mu.Unlock()
		evalCalls++
		shown = nil
		for _, m := range blShownRE.FindAllStringSubmatch(userPrompt, -1) {
			shown = append(shown, m[1])
		}
		// The first shown candidate is named; so is every candidate the
		// prompt does not show, which the answer filter has to drop.
		answer := `[`
		named := map[string]bool{}
		if len(shown) > 0 {
			named[shown[0]] = true
		}
		for _, id := range blCandIDs {
			if !strings.Contains(userPrompt, id) {
				named[id] = true
			}
		}
		for id := range named {
			if len(answer) > 1 {
				answer += ","
			}
			answer += `{"target_id":"` + id + `","type":"topical","confidence":0.9}`
		}
		answer += `]`
		return &llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: answer}}, nil
	})

	backoff := dream.BackoffConfig{Mode: "exp", Factor: 1.6, Grace: 0, MinHours: 12, CapHours: 1080, InertOffset: 7}
	written, err := dream.RunDreamCycle(ctx, pool, r, dream.DreamOptions(), backoff, []string{blScope}, dream.NoThrottle)
	if err != nil {
		t.Fatalf("RunDreamCycle: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if evalCalls != 1 {
		t.Fatalf("dream-eval calls = %d, want 1", evalCalls)
	}
	// Premise: the budget pass showed some candidates and left at least one out.
	if len(shown) == 0 || len(shown) >= len(blCandIDs) {
		t.Fatalf("premise: the eval prompt shows %d of %d candidates; want a prefix with at least one left out", len(shown), len(blCandIDs))
	}
	if written != 1 {
		t.Errorf("cycle wrote %d link(s), want 1 (the named candidate; a candidate the prompt did not show is no answer)", written)
	}
	isShown := map[string]bool{}
	for _, id := range shown {
		isShown[id] = true
	}

	for _, id := range blCandIDs {
		var rel *string
		if err := pool.QueryRow(ctx,
			`SELECT (SELECT relationship FROM context_dream_links WHERE source_block_id = $1::uuid AND target_block_id = $2::uuid)`,
			blSrcID, id).Scan(&rel); err != nil {
			t.Fatalf("read link to %s: %v", id, err)
		}
		lifecycle, supersededBy := readSnapshotState(t, pool, id)
		switch {
		case id == shown[0]:
			if rel == nil || *rel != "topical" || lifecycle != "knowledge" {
				t.Errorf("named candidate %s: link %v, lifecycle %q; want the cycle's topical link and the snapshot reverted", id, deref(rel), lifecycle)
			}
		case isShown[id]:
			if rel != nil || lifecycle != "knowledge" {
				t.Errorf("shown, unnamed candidate %s: link %v, lifecycle %q; want the link deleted and the snapshot reverted (it was evaluated)", id, deref(rel), lifecycle)
			}
		default:
			if rel == nil || *rel != "supersedes" || lifecycle != "snapshot" || supersededBy != blSrcID {
				t.Errorf("candidate %s the budget left out: link %v, lifecycle %q superseded_by %q; want the link and the snapshot as they were (it was not evaluated)",
					id, deref(rel), lifecycle, supersededBy)
			}
		}
	}
}

func deref(s *string) string {
	if s == nil {
		return "<none>"
	}
	return *s
}
