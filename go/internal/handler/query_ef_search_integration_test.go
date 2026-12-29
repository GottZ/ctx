//go:build integration

// query.ef_search on the request path (issue #694): the setting of the live
// configuration reaches the search of POST /api/query, its arm_ranks
// measurement and the channel probe, and GET /api/status names the depth a
// search runs at.
//
//	go test -tags=integration ./internal/handler/ -run 'TestQueryEfSearch|TestTranslatedQuestion' -count=1 -v
package handler

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/recall"
	"github.com/GottZ/ctx/internal/testdb"
)

// efDatabase gives the test database a depth the way an operator does.
func efDatabase(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET hnsw.ef_search = 77', current_database()); END $$`); err != nil {
		t.Fatalf("alter database: %v", err)
	}
}

func efConfig(depth int) *config.Config {
	c := bw2Config()
	c.Query.EfSearch = depth
	return c
}

func TestQueryEfSearchReachesTheRequest(t *testing.T) {
	pool := bw2Setup(t)
	efDatabase(t, pool)
	watched, w := testdb.WatchSetting(t, pool, 4, "hnsw.ef_search", func(sql string) bool {
		return strings.Contains(sql, "FROM ctx_rrf(") || strings.Contains(sql, "FROM ctx_rrf_arms(")
	})
	st := config.NewStore(efConfig(0))
	h := NewQueryHandler(watched, st, bw2Pool(bw2NewBackend(t).srv.URL), nil, blocktype.NewRegistry(), snapshotTestAdmitter(t))

	const plain = `{"query":"` + bw2GoldenQuery + `","synthesize":false}`
	const measured = `{"query":"` + bw2GoldenQuery + `","synthesize":false,"arm_ranks":true}`
	for _, tc := range []struct {
		name  string
		depth int
		admin bool
		body  string
		want  []string
	}{
		{"not set", 0, false, plain, []string{"77"}},
		{"set", 123, false, plain, []string{"123"}},
		{"set, arm_ranks", 123, true, measured, []string{"123", "123"}},
		{"taken back", 0, false, plain, []string{"77"}},
	} {
		if err := st.Replace(efConfig(tc.depth)); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if rec := bw2Do(t, h, bw2AdminKeyID, tc.admin, tc.body); rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		if got := w.Take(); !slices.Equal(got, tc.want) {
			t.Errorf("%s: hnsw.ef_search at the search = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestQueryEfSearchOnTheStatusSurface(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	efDatabase(t, pool)
	ctx := context.Background()
	insertProbeBlock(t, ctx, pool, "private", "Widget Baseline", "widget baseline retrieval fixture content")
	insertProbeCacheRow(t, ctx, pool, probeTestModel, "widget", 5)
	watched, w := testdb.WatchSetting(t, pool, 4, "hnsw.ef_search", func(sql string) bool { return sql == channelProbeSemanticSQL })
	bp := backends.NewPool(nil, nil)
	bp.SeedSnapshotForTest([]backends.Backend{{ID: "e", Name: "e", Trust: backends.TrustFull, Enabled: true, Priority: 1,
		Roles: []string{backends.RoleEmbed}, Model: probeTestModel}})

	for _, tc := range []struct {
		depth         int
		status, probe string
	}{
		{0, "77", "77"},
		{123, "123 (query.ef_search)", "123"},
	} {
		cfg := validTestConfig(time.Hour)
		cfg.Query.EfSearch = tc.depth
		cfg.Status.ChannelProbeInterval = time.Hour
		cfg.Scheduler.ReadScopes = []string{"private"}
		c := NewStatusCollector(watched, bp, fakeDreamMode{}, config.NewStore(cfg), blocktype.NewRegistry(), nil)
		c.Snapshot(ctx)
		waitUntil(t, 10*time.Second, "the db section", func() bool { return c.dbStatsAt.Load() != 0 && !c.dbStatsScan.Load() })
		db := c.Snapshot(ctx).DB
		if db.HNSW.EfSearchEffective != tc.status {
			t.Errorf("query.ef_search = %d: db.hnsw.ef_search_effective = %q, want %q", tc.depth, db.HNSW.EfSearchEffective, tc.status)
		}
		if db.ChannelProbe == nil || db.ChannelProbe.SemanticMs == nil {
			t.Fatalf("query.ef_search = %d: the channel probe measured nothing: %+v", tc.depth, db.ChannelProbe)
		}
		if got := w.Take(); !slices.Equal(got, []string{tc.probe}) {
			t.Errorf("query.ef_search = %d: hnsw.ef_search at the semantic probe = %v, want [%s]", tc.depth, got, tc.probe)
		}
		// The section is cached for an hour here; the setting shows at once.
		changed := *cfg
		changed.Query.EfSearch = 200
		if err := c.cfg.(*config.Store).Replace(&changed); err != nil {
			t.Fatal(err)
		}
		if got := c.Snapshot(ctx).DB.HNSW.EfSearchEffective; got != "200 (query.ef_search)" {
			t.Errorf("after a change to 200: db.hnsw.ef_search_effective = %q", got)
		}
		if err := c.cfg.(*config.Store).Replace(cfg); err != nil {
			t.Fatal(err)
		}
		if got := c.Snapshot(ctx).DB.HNSW.EfSearchEffective; got != tc.status {
			t.Errorf("after the change back: db.hnsw.ef_search_effective = %q, want %q (the cached section must not keep the setting's)", got, tc.status)
		}
	}
}

// TestTranslatedQuestionIsARecallQuery: the embed cache keeps a question's
// vector under the text that was embedded, for a German question its English
// translation. The access log names that text, so the recall check finds the
// vector, however many dream keywords the cache used since. Before, the log
// held the question as it was asked only, and the check measured a stored
// vector in its place.
func TestTranslatedQuestionIsARecallQuery(t *testing.T) {
	pool := bw2Setup(t)
	ctx := context.Background()
	b := bw2NewBackend(t)
	h := bw2Handler(t, pool, b)
	prefix := embed.PrefixQuery.Builtin()
	ask := func(question string) {
		t.Helper()
		if rec := bw2Do(t, h, bw2UserKeyID, false, `{"query":"`+question+`","synthesize":false}`); rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		waitUntil(t, 10*time.Second, "the access log rows", func() bool {
			var n int
			if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_access_log WHERE action = 'query' AND query_text = $1`, question).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n == bw2Blocks
		})
	}
	ask("Wie ist der Zustand der Datenbank?")
	if b.chatHits.Load() == 0 {
		t.Fatal("the question was not translated: the fixture shows nothing")
	}
	var other int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_access_log
		WHERE metadata->>'embedded_text' IS DISTINCT FROM 'database status'`).Scan(&other); err != nil {
		t.Fatal(err)
	}
	if other != 0 {
		t.Errorf("%d rows of the translated question do not name the embedded text", other)
	}
	// What a dream night leaves in the cache: keywords, used after the question.
	for i := range 30 {
		text := fmt.Sprintf("keyword %d", i)
		if _, err := pool.Exec(ctx, `INSERT INTO context_embed_cache (text_hash, model, embedding, text_preview, last_access)
			VALUES ($1, 'test-embed', $2, $3, now() + interval '1 minute')`,
			embedcache.HashKey(embed.PrefixQuery, prefix, text), pgvec.NewVector(bw2Embedding(i)), text); err != nil {
			t.Fatal(err)
		}
	}
	vecs, _, err := recall.SampleLogQueries(ctx, pool, "test-embed", prefix, 20)
	if err != nil {
		t.Fatal(err)
	}
	// bw2NewBackend's vector starts at 0, a keyword's at 0.9.
	if len(vecs) != 1 || vecs[0][0] != 0 {
		t.Errorf("the log sample holds %d vectors, want the one of the question", len(vecs))
	}

	// An untranslated question is logged as before.
	ask("which blocks name the backup")
	var named int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_access_log
		WHERE query_text = 'which blocks name the backup' AND metadata ? 'embedded_text'`).Scan(&named); err != nil {
		t.Fatal(err)
	}
	if named != 0 {
		t.Errorf("%d rows of a question embedded as asked carry embedded_text", named)
	}

	res, err := recall.RunOnceWithHooks(ctx, pool,
		recall.Config{KList: "3", QueriesPerStratum: 5, StrataBounds: "4096,65536", LegTimeoutMS: 60000},
		blocktype.NewRegistry(), recall.Hooks{EmbedModel: "test-embed", EmbedQueryPrefix: prefix})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) == 0 {
		t.Fatal("the run wrote no row")
	}
	for _, r := range res.Rows {
		if r.QuerySource != "log" || r.NQueries != 5 {
			t.Errorf("stratum %s: query_source %q over %d queries, want log over 5", r.Stratum, r.QuerySource, r.NQueries)
		}
	}
}
