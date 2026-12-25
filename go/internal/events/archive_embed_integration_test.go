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
// locks, without waiting for the pick's commit (FOR NO KEY UPDATE against
// the writer's key share, #751 point 1:
// TestArchiveRowsDoNotWaitForThePick). Blocks of a tenant that does not
// record leave no row, and the backend is called all the same.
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
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// aeTap is a server in front of a listEmbedServer's handler that keeps the
// bodies it received and sent, in order, but for the text of a migration's
// space reference: it carries no block's content and gets no row.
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
		if !asksReference(string(raw)) {
			a.mu.Lock()
			a.received, a.sent = append(a.received, raw), append(a.sent, rec.Body.Bytes())
			a.mu.Unlock()
		}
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
		if _, err := s.embedOn(ctx, router, row, ids[:1], []string{"shared"}, backends.SensInternal, "blk-000\n\ncontent 0 of the block"); err != nil {
			t.Fatalf("embedOn: %v", err)
		}
		aeSettle(t, pool, rec)
		received, sent := tap.calls()
		aeCheck(t, pool, "embed-migrate", aeRows(t, pool, "embed-migrate"), received, sent, aeIDs(t, pool), backends.SensInternal)
	})
}

// aeSpy is the recorder behind a tap that keeps the call context each embed
// wire attempt reached the recorder with (nil: none).
type aeSpy struct {
	rec *record.Recorder
	mu  sync.Mutex
	got []*callarchive.Call
}

func (s *aeSpy) Begin(ctx context.Context, w httpx.Wire, path string, body []byte) httpx.TapAttempt {
	if w == httpx.WireOllamaEmbed || w == httpx.WireOpenAIEmbed {
		s.mu.Lock()
		s.got = append(s.got, callarchive.CallFrom(ctx))
		s.mu.Unlock()
	}
	return s.rec.Begin(ctx, w, path, body)
}

func (s *aeSpy) take() []*callarchive.Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.got
	s.got = nil
	return out
}

// aeSpyRecorder is arcEVRecorder on a policy the test changes, behind a spy.
func aeSpyRecorder(t *testing.T, pool *pgxpool.Pool, pol *atomic.Pointer[record.Policy]) (*record.Recorder, *aeSpy) {
	t.Helper()
	rec := record.New(record.Options{Pool: pool, Version: "test", Policy: func() record.Policy { return *pol.Load() }})
	record.Install(rec)
	callarchive.SetEnabled(func() bool { return true })
	t.Cleanup(func() {
		record.Install(nil)
		callarchive.SetEnabled(nil)
	})
	spy := &aeSpy{rec: rec}
	httpx.SetTap(spy)
	return rec, spy
}

// aeRefused holds the attempts of a call the archive refuses: each reached
// the wire without a call context (so nothing was marshalled for one), and
// each counted under the reason and not as skipped_no_context, nothing
// recorded.
func aeRefused(t *testing.T, name string, got []*callarchive.Call, before, after record.Stats, counter func(record.Stats) int64) {
	t.Helper()
	if len(got) == 0 {
		t.Fatalf("%s: no wire attempt — the case would prove nothing", name)
	}
	for i, c := range got {
		if c != nil {
			t.Errorf("%s: attempt %d reached the wire with a call context (inputs %d B) — it was built for a call the archive refuses", name, i, len(c.Inputs))
		}
	}
	if counter(after)-counter(before) != int64(len(got)) || after.SkippedNoContext != before.SkippedNoContext || after.Recorded != before.Recorded {
		t.Errorf("%s: counters %+v → %+v, want %d under the reason, none as no context", name, before, after, len(got))
	}
}

// TestArchiveEmbedSitesAskTheArchiveFirst (#748, the rule of #680 layer 2)
// on the scheduler's embed calls: a backfill list (its attempt runs on a
// unit acquired before the call) and an embedding migration round that the
// archive would refuse — the pipeline not listed, the blocks above
// archive.max_sensitivity, the blocks of a tenant the recorder has read
// and that does not record — reach the wire without a call context, so the
// blocks' texts are not marshalled for one, and count under the reason as
// before. The backend gets every call; an admitted call still writes its
// row.
func TestArchiveEmbedSitesAskTheArchiveFirst(t *testing.T) {
	pool := ctxdSizedPool(t, testdb.SetupTestDB(t))
	ctx := context.Background()
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	s.embedVerifySync = true
	other := arcEVTenant(t, pool, "ae-adm-other", "ae-adm-other-scope")
	var pol atomic.Pointer[record.Policy]
	setPol := func(pipeline string, maxSens backends.Sensitivity, tenants ...string) {
		p := arcEVPolicy(pipeline, maxSens, tenants...)
		pol.Store(&p)
	}
	setPol("embed-backfill", backends.SensCredentials, store.DefaultTenantID)
	rec, spy := aeSpyRecorder(t, pool, &pol)
	seq := 0
	// backfill seeds three pending blocks and runs one pick: a list of
	// three on four slots.
	backfill := func(t *testing.T) ([]*callarchive.Call, record.Stats, record.Stats) {
		t.Helper()
		for range 3 {
			seq++
			aeSeedPending(t, pool, fmt.Sprintf("adm-%03d", seq), "shared", time.Duration(100-seq)*time.Minute)
		}
		srv := newListEmbedServer(t, nil)
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{embedPoolRow("embed-a", srv.srv.URL, 100)})
		before := rec.Stats()
		if _, err := s.backfillStep(ctx, backfillRouter(bpool, slotDispatcher(t, map[string]int{srv.srv.URL: 4})), bfCfg(0, 0), nil); err != nil {
			t.Fatalf("backfill: %v", err)
		}
		aeSettle(t, pool, rec)
		return spy.take(), before, rec.Stats()
	}
	// migrate seeds three migratable blocks and runs one round: a list of
	// three on four slots. The check of the row, whose reference names no block
	// and no scope, has a cycle of its own before it.
	migrate := func(t *testing.T) ([]*callarchive.Call, record.Stats, record.Stats) {
		t.Helper()
		for range 3 {
			seq++
			seedMigratableBlock(t, pool, fmt.Sprintf("adm-%03d", seq), "content of a migrated block", "internal", time.Duration(100-seq)*time.Minute)
		}
		srv := newListEmbedServer(t, nil)
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{embedNextPoolRow("embed-a", srv.srv.URL, 100)})
		router := backfillRouter(bpool, slotDispatcher(t, map[string]int{srv.srv.URL: 4}))
		if err := s.runEmbedMigrationCycle(ctx, router, migCfg(0, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		aeSettle(t, pool, rec)
		spy.take()
		before := rec.Stats()
		if err := s.runEmbedMigrationCycle(ctx, router, migCfg(3, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		aeSettle(t, pool, rec)
		return spy.take(), before, rec.Stats()
	}
	clear := func() {
		clearBlocks(t, pool)
		_, _ = pool.Exec(ctx, `DELETE FROM context_embed_failures`)
		_, _ = pool.Exec(ctx, `DELETE FROM context_call_archive`)
	}
	unlisted := func(st record.Stats) int64 { return st.SkippedUnlisted }
	above := func(st record.Stats) int64 { return st.SkippedSensitivity }
	tenantOff := func(st record.Stats) int64 { return st.SkippedTenant }

	t.Run("backfill", func(t *testing.T) {
		defer clear()
		setPol("embed-backfill", backends.SensCredentials, store.DefaultTenantID)
		got, before, after := backfill(t)
		if len(got) != 1 || got[0] == nil || len(got[0].Inputs) == 0 || after.Recorded != before.Recorded+1 || len(aeRows(t, pool, "embed-backfill")) != 1 {
			t.Fatalf("admitted: attempts %v, recorded %d → %d; want one list with its inputs and its row", got, before.Recorded, after.Recorded)
		}
		setPol("embed-migrate", backends.SensCredentials, store.DefaultTenantID)
		got, before, after = backfill(t)
		aeRefused(t, "pipeline not listed", got, before, after, unlisted)
		setPol("embed-backfill", backends.SensPersonal, store.DefaultTenantID) // the pick resolves at credentials
		got, before, after = backfill(t)
		aeRefused(t, "above the ceiling", got, before, after, above)
		// A tenant that does not record: the writer read the scope's tenant
		// when it wrote the admitted list's row, so the call knows it.
		setPol("embed-backfill", backends.SensCredentials, other)
		got, before, after = backfill(t)
		aeRefused(t, "a tenant that does not record", got, before, after, tenantOff)
	})

	t.Run("migrate", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		defer func() { _, _ = pool.Exec(ctx, `DELETE FROM context_call_archive`) }()
		seedMigrationRow(t, pool, "running")
		setPol("embed-migrate", backends.SensCredentials, store.DefaultTenantID)
		got, before, after := migrate(t)
		if len(got) != 1 || got[0] == nil || len(got[0].Inputs) == 0 || after.Recorded != before.Recorded+1 {
			t.Fatalf("admitted: attempts %v, recorded %d → %d; want one list with its inputs and its row", got, before.Recorded, after.Recorded)
		}
		setPol("embed-backfill", backends.SensCredentials, store.DefaultTenantID)
		got, before, after = migrate(t)
		aeRefused(t, "pipeline not listed", got, before, after, unlisted)
		setPol("embed-migrate", backends.SensPublic, store.DefaultTenantID) // the blocks are internal
		got, before, after = migrate(t)
		aeRefused(t, "above the ceiling", got, before, after, above)
		setPol("embed-migrate", backends.SensCredentials, other) // the writer read the scope's tenant at the admitted row
		got, before, after = migrate(t)
		aeRefused(t, "a tenant that does not record", got, before, after, tenantOff)
	})
}

// TestArchiveMigrationSpaceCheckNamesTheAnchorsScope (#748, B2 of the
// review): the space check of a row that moved (checkMigrationRow, embedOn)
// embeds a block the migration stored from another configuration, and its row
// names that block's scope — here a scope of a second tenant, the only one
// that records: a row named under any other scope (the default tenant's
// shared) would be refused, or name the wrong tenant. The text of the space
// reference carries no block's content: its call names no scope and gets
// neither a call context nor a row.
func TestArchiveMigrationSpaceCheckNamesTheAnchorsScope(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const scope = "ae-mig-second-scope"
	second := arcEVTenant(t, pool, "ae-mig-second", scope)
	var pol atomic.Pointer[record.Policy]
	only := arcEVPolicy("embed-migrate", backends.SensCredentials, second)
	pol.Store(&only)
	rec, spy := aeSpyRecorder(t, pool, &pol)
	seedReference(t, pool, seedMigrationRow(t, pool, "running"), spaceVec(1))
	seedMigrationModels(t, pool)
	vec := make([]float32, embed.TargetDims)
	for i := range vec {
		vec[i] = float32((i%3)-1) * 0.03
	}
	for i := range 4 {
		b, err := store.UpsertBlock(ctx, pool, "learnings", fmt.Sprintf("anchor-%d", i), fmt.Sprintf("content %d", i), nil, nil,
			scope, true, store.SensitivityWrite{Value: backends.SensInternal}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.StoreEmbedding(ctx, pool, b.ID, migFromModel, vec); err != nil {
			t.Fatal(err)
		}
	}
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	router := func(rows ...backends.Backend) *dream.Router {
		bp := backends.NewPool(nil, nil)
		bp.SeedSnapshotForTest(rows)
		return backfillRouter(bp, d)
	}
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	s.embedVerifySync = true
	cycle := func(r *dream.Router) {
		t.Helper()
		if err := s.runEmbedMigrationCycle(ctx, r, migCfg(2, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		aeSettle(t, pool, rec)
	}
	a, moved := newSpaceServer(t, 1), newSpaceServer(t, 1)
	cycle(router(embedNextPoolRow("embed-a", a.url, 100)))
	if got := countNextEmbedded(t, pool); got != 2 {
		t.Fatalf("premise: stored after the first cycle = %d, want 2", got)
	}
	anchors := map[string]bool{}
	rs, err := pool.Query(ctx, `SELECT id::text FROM context_blocks WHERE embedding_next IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	for rs.Next() {
		var id string
		if err := rs.Scan(&id); err != nil {
			t.Fatal(err)
		}
		anchors[id] = true
	}
	rs.Close()
	spy.take()
	stored := len(aeRows(t, pool, "embed-migrate"))
	// The same row at another address: the cycle checks it on the reference
	// and on a block the migration stored from the old address, then the row
	// stores.
	cycle(router(embedNextPoolRow("embed-a", moved.url, 100)))
	if got := countNextEmbedded(t, pool); got != 4 {
		t.Fatalf("premise: stored after the moved row's check = %d, want 4", got)
	}
	attempts := spy.take()
	checked, reference := 0, 0
	for i, c := range attempts {
		if c == nil { // no scope: nothing the archive could file the call under
			reference++
			continue
		}
		if len(c.BlockIDs) == 1 && anchors[c.BlockIDs[0]] {
			checked++ // the space check: a block stored in the first cycle
		}
		if !slices.Equal(c.Scopes, []string{scope}) {
			t.Errorf("attempt %d over blocks %v names scopes %v, want the blocks' scope %s", i, c.BlockIDs, c.Scopes, scope)
		}
	}
	if checked != 1 || reference != 1 {
		t.Fatalf("premise: the check embedded %d blocks the first cycle stored and the reference %d times, want 1 and 1", checked, reference)
	}
	rows := aeRows(t, pool, "embed-migrate")[stored:]
	if len(rows) != len(attempts)-reference {
		t.Fatalf("%d rows for %d wire calls over blocks, want one each (a row under another scope is refused: its tenant does not record)", len(rows), len(attempts)-reference)
	}
	for i, row := range rows {
		if !slices.Equal(row.scopes, []string{scope}) {
			t.Errorf("row %d: scopes %v blocks %v, want %s", i, row.scopes, row.blockIDs, scope)
		}
	}
}
