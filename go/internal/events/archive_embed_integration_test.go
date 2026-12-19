//go:build integration

// The call archive (#680 layer 3) on the scheduler's embed calls: the
// backfill (a list on a slot target, a refused list again block by block, a
// single block) and the embedding migration (a list, its singles, the
// space check of a row on one block, embedOn). Every wire call is one row of
// its pipeline that names the scope and the id of every block it embedded,
// in a background call (no caller), with inputs that list the blocks' texts
// in the order of their ids, the request and the answer byte for byte as the
// backend received and sent them, and the bridge to its llmlog row. The
// backfill's rows are written while its pick still holds the blocks' row
// locks: the writer's insert waits for the pick's commit. Blocks of a tenant
// that does not record leave no row, and the backend is called all the same.
//
//	go test -tags=integration ./internal/events/ -run TestArchivePipelineEmbed -count=1 -v
package events

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// aeTap is a server in front of a listEmbedServer's handler that keeps the
// bodies it received and sent, in order.
type aeTap struct {
	srv            *httptest.Server
	mu             sync.Mutex
	received, sent [][]byte
}

func newAETap(t *testing.T, ls *listEmbedServer) *aeTap {
	t.Helper()
	a := &aeTap{}
	a.srv = httptest.NewServer(a.wrap(ls.srv.Config.Handler))
	t.Cleanup(a.srv.Close)
	return a
}

func (a *aeTap) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		a.mu.Lock()
		a.received, a.sent = append(a.received, raw), append(a.sent, rec.Body.Bytes())
		a.mu.Unlock()
		for k, vs := range rec.Header() {
			w.Header()[k] = vs
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	})
}

func (a *aeTap) calls() (received, sent [][]byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.received), slices.Clone(a.sent)
}

type aeRow struct {
	callID, pipeline, sensitivity string
	status                        *int16
	scopes, blockIDs              []string
	req, resp, inputs             []byte
}

func aeRows(t *testing.T, pool *pgxpool.Pool, pipeline string) []aeRow {
	t.Helper()
	rs, err := pool.Query(context.Background(), `SELECT call_id::text, pipeline, coalesce(sensitivity,''), status, scopes,
	    coalesce(block_ids::text[], '{}'), request_z, response_z, inputs_z
	  FROM context_call_archive WHERE pipeline = $1 ORDER BY created_at, id`, pipeline)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []aeRow
	for rs.Next() {
		var r aeRow
		var reqZ, respZ, inZ []byte
		if err := rs.Scan(&r.callID, &r.pipeline, &r.sensitivity, &r.status, &r.scopes, &r.blockIDs, &reqZ, &respZ, &inZ); err != nil {
			t.Fatal(err)
		}
		r.req, r.resp, r.inputs = arcEVUnz(t, reqZ), arcEVUnz(t, respZ), arcEVUnz(t, inZ)
		out = append(out, r)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// aeCheck holds the rows of pipeline against the calls the backend got, one
// row per call in order: request and answer as they crossed the wire, the
// scopes of the blocks the inputs list (read from the block table: a list
// that mixes scopes names each), the blocks, the sensitivity the call
// resolved at, the background's empty caller and the llmlog bridge.
func aeCheck(t *testing.T, pool *pgxpool.Pool, pipeline string, rows []aeRow, received, sent [][]byte, idOf map[string]string, sens backends.Sensitivity) {
	t.Helper()
	if len(rows) != len(received) {
		t.Fatalf("%d %s rows for %d wire calls", len(rows), pipeline, len(received))
	}
	for i, r := range rows {
		if !bytes.Equal(r.req, received[i]) || !bytes.Equal(r.resp, sent[i]) {
			t.Errorf("row %d: request or answer is not the bytes of the wire call", i)
		}
		var in embed.ArchiveInputs
		if err := json.Unmarshal(r.inputs, &in); err != nil {
			t.Fatalf("row %d: inputs %s: %v", i, r.inputs, err)
		}
		if in.Side != "document" || len(in.Texts) != len(in.BlockIDs) || len(in.Texts) == 0 {
			t.Fatalf("row %d: inputs %+v", i, in)
		}
		for k, id := range in.BlockIDs {
			marker := blockMarker.FindString(in.Texts[k])
			quoted, _ := json.Marshal(in.Texts[k]) // as the body carries it, behind the model's prefix
			if idOf[marker] != id || !strings.Contains(string(received[i]), strings.Trim(string(quoted), `"`)) {
				t.Errorf("row %d: text %d (%s) is not block %s's, or not in the request", i, k, marker, id)
			}
		}
		want := slices.Clone(in.BlockIDs)
		slices.Sort(want)
		var scopes []string
		if err := pool.QueryRow(context.Background(), `SELECT array_agg(DISTINCT scope ORDER BY scope) FROM context_blocks WHERE id = ANY($1::uuid[])`,
			in.BlockIDs).Scan(&scopes); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(r.blockIDs, want) || !slices.Equal(r.scopes, scopes) || r.sensitivity != string(sens) {
			t.Errorf("row %d: block_ids %v scopes %v sensitivity %q, want %v %v %s", i, r.blockIDs, r.scopes, r.sensitivity, want, scopes, sens)
		}
		var n int
		if err := pool.QueryRow(context.Background(), `SELECT count(*)::int FROM context_llm_log WHERE pipeline = $1 AND metadata->>'call_id' = $2 AND api_key_id IS NULL`,
			pipeline, r.callID).Scan(&n); err != nil || n != 1 {
			t.Errorf("row %d: llmlog rows with its call_id: %d (%v), want 1", i, n, err)
		}
	}
}

// aeIDs maps the blocks' markers (blk-NNN) to their ids.
func aeIDs(t *testing.T, pool *pgxpool.Pool) map[string]string {
	t.Helper()
	rs, err := pool.Query(context.Background(), `SELECT title, id::text FROM context_blocks`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	out := map[string]string{}
	for rs.Next() {
		var title, id string
		if err := rs.Scan(&title, &id); err != nil {
			t.Fatal(err)
		}
		out[blockMarker.FindString(title)] = id
	}
	return out
}

// aeSeedPending is seedPendingBlock in scope.
func aeSeedPending(t *testing.T, pool *pgxpool.Pool, title, scope string, age time.Duration) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO context_blocks (category, title, content, scope, created_at, updated_at)
		 VALUES ('learnings', $1, $2, $3, now() - $4::interval, now())`,
		title, "content of "+title, scope, age.String()); err != nil {
		t.Fatalf("seed block %s: %v", title, err)
	}
}

// aeMixedScopes seeds n pending blocks blk-000… (oldest first), every
// second one in private, the others in shared: both scopes of the default
// tenant, so one list mixes them.
func aeMixedScopes(t *testing.T, pool *pgxpool.Pool, n int) {
	t.Helper()
	for i := range n {
		scope := "shared"
		if i%2 == 1 {
			scope = "private"
		}
		aeSeedPending(t, pool, fmt.Sprintf("blk-%03d", i), scope, time.Duration(n-i)*time.Minute)
	}
}

func aeSettle(t *testing.T, pool *pgxpool.Pool, rec *record.Recorder) {
	t.Helper()
	arcEVSettle(t, pool, rec)
}

func TestArchivePipelineEmbedBackfill(t *testing.T) {
	pool := ctxdSizedPool(t, testdb.SetupTestDB(t))
	ctx := context.Background()
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	run := func(t *testing.T, srv *listEmbedServer, slots, picks int) ([][]byte, [][]byte) {
		t.Helper()
		tap := newAETap(t, srv)
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{embedPoolRow("embed-a", tap.srv.URL, 100)})
		d := slotDispatcher(t, map[string]int{tap.srv.URL: slots})
		for range picks {
			if _, err := s.backfillStep(ctx, backfillRouter(bpool, d), bfCfg(0, 0), nil); err != nil {
				t.Fatalf("backfill: %v", err)
			}
		}
		return tap.calls()
	}
	clear := func() {
		clearBlocks(t, pool)
		_, _ = pool.Exec(ctx, `DELETE FROM context_embed_failures`)
		_, _ = pool.Exec(ctx, `DELETE FROM context_call_archive`)
		_, _ = pool.Exec(ctx, `DELETE FROM context_llm_log`)
	}

	t.Run("listed_tenant", func(t *testing.T) {
		defer clear()
		rec := arcEVRecorder(t, pool, arcEVPolicy("embed-backfill", backends.SensCredentials, store.DefaultTenantID))
		// A list of three on four slots, then the fourth block alone; the
		// list mixes the default tenant's two scopes.
		aeMixedScopes(t, pool, 4)
		received, sent := run(t, newListEmbedServer(t, nil), 4, 2)
		aeSettle(t, pool, rec)
		if len(received) != 2 {
			t.Fatalf("%d wire calls, want a list and a single", len(received))
		}
		rows := aeRows(t, pool, "embed-backfill")
		aeCheck(t, pool, "embed-backfill", rows, received, sent, aeIDs(t, pool), backends.SensCredentials)
		if !slices.Equal(rows[0].scopes, []string{"private", "shared"}) {
			t.Errorf("the list's row names %v, want both scopes of its blocks", rows[0].scopes)
		}
	})

	t.Run("refused_list_goes_single", func(t *testing.T) {
		defer clear()
		rec := arcEVRecorder(t, pool, arcEVPolicy("embed-backfill", backends.SensCredentials, store.DefaultTenantID))
		seedMarkedPending(t, s, 4)
		srv := newListEmbedServer(t, func(blocks []string) (int, int, time.Duration) {
			if slices.Contains(blocks, "blk-001") {
				return http.StatusBadRequest, 0, 0
			}
			return 0, embed.TargetDims, 0
		})
		received, sent := run(t, srv, 5, 1)
		aeSettle(t, pool, rec)
		if len(received) != 5 {
			t.Fatalf("%d wire calls, want a list of four and four singles", len(received))
		}
		rows := aeRows(t, pool, "embed-backfill")
		aeCheck(t, pool, "embed-backfill", rows, received, sent, aeIDs(t, pool), backends.SensCredentials)
		if rows[0].status == nil || *rows[0].status != http.StatusBadRequest || len(rows[0].blockIDs) != 4 {
			t.Errorf("the refused list's row: status %v, %d blocks — want 400 and the four", rows[0].status, len(rows[0].blockIDs))
		}
	})

	t.Run("unlisted_tenant", func(t *testing.T) {
		defer clear()
		other := arcEVTenant(t, pool, "ae-other", "ae-other-scope")
		rec := arcEVRecorder(t, pool, arcEVPolicy("embed-backfill", backends.SensCredentials, other))
		seedMarkedPending(t, s, 2)
		received, _ := run(t, newListEmbedServer(t, nil), 4, 1)
		aeSettle(t, pool, rec)
		if len(received) == 0 {
			t.Fatal("the backend got no call — the test would prove nothing")
		}
		if n := len(aeRows(t, pool, "embed-backfill")); n != 0 {
			t.Errorf("%d rows for blocks of a tenant that does not record", n)
		}
		if st := rec.Stats(); st.SkippedTenant != int64(len(received)) || st.SkippedNoContext != 0 {
			t.Errorf("stats %+v, want %d skipped for the tenant", st, len(received))
		}
	})
}

func TestArchivePipelineEmbedMigrate(t *testing.T) {
	pool := ctxdSizedPool(t, testdb.SetupTestDB(t))
	ctx := context.Background()
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	s.embedVerifySync = true
	seed := func(title, content string, age time.Duration) string {
		return seedMigratableBlock(t, pool, title, content, "internal", age)
	}

	t.Run("list_and_its_singles", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		defer func() { _, _ = pool.Exec(ctx, `DELETE FROM context_call_archive`) }()
		rec := arcEVRecorder(t, pool, arcEVPolicy("embed-migrate", backends.SensCredentials, store.DefaultTenantID))
		seedMigrationRow(t, pool, "running")
		ids := seedMarkedBlocks(t, seed, 3, 40)
		// The list mixes the default tenant's two scopes.
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET scope = 'private' WHERE id = $1::uuid`, ids[1]); err != nil {
			t.Fatal(err)
		}
		srv := newListEmbedServer(t, func(blocks []string) (int, int, time.Duration) {
			if len(blocks) > 1 {
				return http.StatusInternalServerError, 0, 0
			}
			return 0, embed.TargetDims, 0
		})
		tap := newAETap(t, srv)
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{embedNextPoolRow("embed-a", tap.srv.URL, 100)})
		d := slotDispatcher(t, map[string]int{tap.srv.URL: 4})
		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, d), migCfg(3, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		aeSettle(t, pool, rec)
		received, sent := tap.calls()
		if len(received) != 4 {
			t.Fatalf("%d wire calls, want a list of three and three singles", len(received))
		}
		rows := aeRows(t, pool, "embed-migrate")
		aeCheck(t, pool, "embed-migrate", rows, received, sent, aeIDs(t, pool), backends.SensInternal)
		if !slices.Equal(rows[0].scopes, []string{"private", "shared"}) {
			t.Errorf("the list's row names %v, want both scopes of its blocks", rows[0].scopes)
		}
	})

	t.Run("the_space_check_of_a_row", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		defer func() { _, _ = pool.Exec(ctx, `DELETE FROM context_call_archive`) }()
		rec := arcEVRecorder(t, pool, arcEVPolicy("embed-migrate", backends.SensCredentials, store.DefaultTenantID))
		ids := seedMarkedBlocks(t, seed, 1, 40)
		srv := newListEmbedServer(t, nil)
		tap := newAETap(t, srv)
		row := embedNextPoolRow("embed-a", tap.srv.URL, 100)
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{row})
		router := backfillRouter(bpool, slotDispatcher(t, map[string]int{tap.srv.URL: 4}))
		if _, err := s.embedOn(ctx, router, row, ids[0], "shared", backends.SensInternal, "blk-000\n\ncontent 0 of the block"); err != nil {
			t.Fatalf("embedOn: %v", err)
		}
		aeSettle(t, pool, rec)
		received, sent := tap.calls()
		aeCheck(t, pool, "embed-migrate", aeRows(t, pool, "embed-migrate"), received, sent, aeIDs(t, pool), backends.SensInternal)
	})
}
