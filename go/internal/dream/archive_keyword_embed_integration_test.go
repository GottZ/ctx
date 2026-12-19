//go:build integration

package dream

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/prompts"
)

// The call archive (#680 layer 3) on the dream's keyword embeds: the
// keywords of one source block are text the model wrote about that block,
// so each wire call's row names the block's scope and id, at the block's
// sensitivity, the keyword embeds of one source are one group, each row is
// bridged to its llmlog row, and its inputs are the keyword on the query
// side. A keyword the cache answers makes no wire call and no row. A block
// of a tenant that does not record leaves no row, and the backend is
// called all the same.
//
//	go test -tags=integration ./internal/dream/ -run TestArchivePipelineKeywordEmbed -count=1 -v

// kweBackend is an OpenAI-wire embed backend that keeps each body it
// received and each answer it sent.
func kweBackend(t *testing.T) *aplWire {
	t.Helper()
	w := &aplWire{}
	w.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		vec := make([]float64, embed.TargetDims)
		for i := range vec {
			vec[i] = float64(i%5) - 1.75
		}
		ans, _ := json.Marshal(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": vec}},
			"usage": map[string]int{"prompt_tokens": 6}})
		w.mu.Lock()
		w.sent, w.got = append(w.sent, raw), append(w.got, ans)
		w.mu.Unlock()
		rw.Header().Set("Content-Type", "application/json")
		_, _ = rw.Write(ans)
	}))
	t.Cleanup(w.srv.Close)
	return w
}

// kweRouter is aplRouter with an embed row on host.
func kweRouter(t *testing.T, ctx context.Context, pool *pgxpool.Pool, host string) *Router {
	t.Helper()
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{{
		ID: "kwe-row", Name: "kwe-row", Host: host, Protocol: backends.ProtocolOpenAI,
		Trust: backends.TrustFull, Locality: "lan", Roles: []string{backends.RoleEmbed},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m-emb"}}, Priority: 100, Enabled: true,
	}})
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	if reg.Health() != blocktype.HealthOK {
		t.Fatalf("registry boot degraded: %s", reg.Health())
	}
	return &Router{Pool: p, Admit: testAdmit(), Blocktypes: reg}
}

func TestArchivePipelineKeywordEmbed(t *testing.T) {
	keywords := []string{"Schwelle", "harrier", "Schwelle"} // the third is a cache hit

	t.Run("listed tenant", func(t *testing.T) {
		ctx, pool, a, _ := aplSetup(t)
		w := kweBackend(t)
		r := kweRouter(t, ctx, pool, w.srv.URL)
		block := aplBlock(t, ctx, pool, r, aplScopeA1, "Schwelle des Modells", "Die Schwelle liegt bei 0,995.", backends.SensPersonal)
		rec := archiveTestRecorder(t, aplPolicy(a, "dream-keyword-embed"), record.Options{Pool: pool, Version: "test"})

		if _, _, err := searchByKeywords(ctx, pool, r, r.TypeSet(ctx), keywords, []string{aplScopeA1}, &block); err != nil {
			t.Fatalf("searchByKeywords: %v", err)
		}
		aplSettle(t, ctx, pool, rec)
		sent, answers := w.calls()
		if len(sent) != 2 {
			t.Fatalf("the backend got %d calls, want 2 (the repeated keyword is a cache hit)", len(sent))
		}
		rows := aplRows(t, ctx, pool)
		if len(rows) != 2 {
			t.Fatalf("archive rows = %d, want 2", len(rows))
		}
		if rows[0].groupID == "" || rows[0].groupID != rows[1].groupID || rows[0].callID == rows[1].callID {
			t.Errorf("rows %s/%s in groups %q/%q, want one group of two calls", rows[0].callID, rows[1].callID, rows[0].groupID, rows[1].groupID)
		}
		var texts []string
		for i, row := range rows {
			aplCheckRow(t, ctx, pool, i, row, aplWant{pipeline: "dream-keyword-embed", prompt: prompts.Identity{},
				scopes: []string{aplScopeA1}, blockIDs: []string{block.ID}, sensitivity: backends.SensPersonal}, sent[i], answers[i])
			var in embed.ArchiveInputs
			aplInputs(t, row, &in)
			if in.Side != "query" || len(in.Texts) != 1 || len(in.BlockIDs) != 0 {
				t.Errorf("row %d: inputs %+v, want one keyword on the query side", i, in)
			}
			texts = append(texts, in.Texts...)
		}
		if !slices.Equal(texts, keywords[:2]) {
			t.Errorf("inputs' texts %q, want the keywords %q", texts, keywords[:2])
		}
		aplCheckRecorded(t, rec, 2)
	})

	t.Run("unlisted tenant", func(t *testing.T) {
		ctx, pool, a, _ := aplSetup(t)
		w := kweBackend(t)
		r := kweRouter(t, ctx, pool, w.srv.URL)
		block := aplBlock(t, ctx, pool, r, aplScopeB1, "Schwelle des Modells", "Die Schwelle liegt bei 0,995.", backends.SensPersonal)
		rec := archiveTestRecorder(t, aplPolicy(a, "dream-keyword-embed"), record.Options{Pool: pool})
		if _, _, err := searchByKeywords(ctx, pool, r, r.TypeSet(ctx), keywords[:2], []string{aplScopeB1}, &block); err != nil {
			t.Fatalf("searchByKeywords: %v", err)
		}
		aplCheckSkippedTenant(t, ctx, pool, rec, w)
	})
}
