//go:build integration

package record_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

//	go test -tags=integration ./internal/callarchive/record/ -count=1 -v

type fixture struct {
	pool *pgxpool.Pool
	srv  *httptest.Server
	pol  atomic.Pointer[record.Policy]
	rec  *record.Recorder
}

// fixtureTenants maps each scope the running test's fixture assigned to the
// tenant it assigned it to; anchor reads it. The package's tests do not run
// in parallel.
var fixtureTenants sync.Map

// anchor ties a call that shows no block to the tenant of its first scope,
// as a request's caller does (callarchive.Call.Own): its home scope is that
// scope, its tenant the one the fixture gave the scope — a scope the
// fixture never assigned leaves the call unanchored, and Begin refuses it.
func anchor(t *testing.T, c *callarchive.Call) {
	t.Helper()
	if len(c.BlockIDs) > 0 || len(c.Scopes) == 0 {
		return
	}
	c.HomeScope = c.Scopes[0]
	if v, ok := fixtureTenants.Load(c.HomeScope); ok {
		c.HomeTenant = v.(string)
	}
}

func newFixture(t *testing.T, opts record.Options) *fixture {
	t.Helper()
	f := &fixture{pool: testdb.SetupTestDB(t)}
	fixtureTenants.Clear()
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":"A"}}],"echo_len":%d}`, len(raw))
	}))
	t.Cleanup(f.srv.Close)
	p := record.Policy{Record: true, Tenants: map[string]bool{}, Pipelines: map[string]bool{"guard-verdict": true, "dream-eval": true},
		MaxSensitivity: "credentials", MaxBytes: 1 << 30, PipelineShare: 1}
	f.pol.Store(&p)
	opts.Pool = f.pool
	opts.Policy = func() record.Policy { return *f.pol.Load() }
	f.rec = record.New(opts)
	record.Install(f.rec)
	t.Cleanup(func() { record.Install(nil) })
	return f
}

func (f *fixture) setPolicy(mod func(p *record.Policy)) {
	p := *f.pol.Load()
	mod(&p)
	f.pol.Store(&p)
}

func (f *fixture) tenant(t *testing.T, slug string, scopes ...string) string {
	t.Helper()
	ctx := context.Background()
	tn, err := store.CreateTenant(ctx, f.pool, slug, slug)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range scopes {
		if _, err := store.AssignTenantScope(ctx, f.pool, tn.ID, s, nil); err != nil {
			t.Fatal(err)
		}
		fixtureTenants.Store(s, tn.ID)
	}
	return tn.ID
}

// call makes one model call through the tap with a call context of
// pipeline over scopes and returns the answer.
func (f *fixture) call(t *testing.T, pipeline string, scopes ...string) []byte {
	t.Helper()
	return f.callShowing(t, pipeline, nil, scopes...)
}

// callShowing is call for a prompt that shows the blocks blockIDs.
func (f *fixture) callShowing(t *testing.T, pipeline string, blockIDs []string, scopes ...string) []byte {
	t.Helper()
	c := callarchive.NewCall(pipeline)
	c.Scopes, c.Sensitivity, c.Nonces = scopes, "internal", []string{"0123456789abcdef"}
	c.BlockIDs = blockIDs
	anchor(t, c)
	c.Inputs = json.RawMessage(`{"n":"x"}`)
	ctx := callarchive.WithCall(context.Background(), c)
	body := []byte(`{"messages":[{"role":"user","content":"id=0123456789abcdef"}]}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.srv.URL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := httpx.DoRetryOnce(http.DefaultClient, req, body, httpx.WireOpenAIChat)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, _ := io.ReadAll(resp.Body)
	return got
}

func (f *fixture) settle(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := f.rec.Settle(ctx); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) rows(t *testing.T, where string, args ...any) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*)::int FROM context_call_archive WHERE `+where, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *fixture) setting(t *testing.T, scope, value string) {
	t.Helper()
	if err := pgxdb.Write(context.Background(), f.pool, pgxdb.At("test setting"), func(tx pgx.Tx) error {
		return store.UpsertSetting(context.Background(), tx, "archive.opt_out", scope, json.RawMessage(value), nil)
	}); err != nil {
		t.Fatal(err)
	}
}

// TestRecordTenantSwitch is acceptance 3 and 5 of #677 at the writer: a row
// is written only when every scope of the call belongs to an active tenant
// archive.tenants lists and that has not opted out — decided per row, never
// from the run that made the call (a background run without a tenant
// binding that picks a block of an unlisted tenant writes nothing).
func TestRecordTenantSwitch(t *testing.T) {
	f := newFixture(t, record.Options{})
	a := f.tenant(t, "arch-a", "arch-a1", "arch-a2")
	b := f.tenant(t, "arch-b", "arch-b1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })

	f.call(t, "guard-verdict", "arch-a1")
	f.call(t, "guard-verdict", "arch-b1")            // tenant B is not listed
	f.call(t, "guard-verdict", "arch-a1", "arch-b1") // mixed: B is off
	f.call(t, "guard-verdict", "arch-a1", "arch-a2") // a neighbour in A's second scope
	f.call(t, "guard-verdict", "arch-nowhere")       // a scope of no tenant
	f.call(t, "dream-recurrence", "arch-a1")         // a pipeline not listed
	f.settle(t)
	if n := f.rows(t, `true`); n != 2 {
		t.Errorf("rows = %d, want 2", n)
	}
	if n := f.rows(t, `scopes = ARRAY['arch-a1','arch-a2']`); n != 1 {
		t.Errorf("the verdict with a neighbour in A's second scope carries both scopes: %d rows", n)
	}
	if n := f.rows(t, `scopes && ARRAY['arch-b1','arch-nowhere']`); n != 0 {
		t.Errorf("%d rows name a scope of a tenant that does not record", n)
	}
	s := f.rec.Stats()
	if s.Recorded != 2 || s.SkippedTenant != 3 || s.SkippedUnlisted != 1 {
		t.Errorf("stats %+v, want 2 recorded, 3 skipped for the tenant, 1 for the pipeline", s)
	}

	// Both on: the mixed call is written.
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true, b: true} })
	f.call(t, "guard-verdict", "arch-a1", "arch-b1")
	f.settle(t)
	if n := f.rows(t, `scopes = ARRAY['arch-a1','arch-b1']`); n != 1 {
		t.Errorf("mixed call with both tenants on: %d rows, want 1", n)
	}

	// A's opt-out in one of its scopes, then the server-admin's at _global.
	// The writer decides at the insert, so each switch waits for the rows
	// made under the one before.
	before := f.rows(t, `true`)
	f.setting(t, "arch-a2", "true")
	f.call(t, "guard-verdict", "arch-a1")
	f.settle(t)
	f.setting(t, "arch-a2", "false")
	f.setting(t, "_global", "true")
	f.call(t, "guard-verdict", "arch-a1")
	f.call(t, "guard-verdict", "arch-b1")
	f.settle(t)
	f.setting(t, "_global", "false")
	if n := f.rows(t, `true`); n != before {
		t.Errorf("rows after the opt-outs %d, want %d", n, before)
	}
	f.call(t, "guard-verdict", "arch-a1")
	f.settle(t)
	if n := f.rows(t, `true`); n != before+1 {
		t.Errorf("rows after the opt-out ended %d, want %d", n, before+1)
	}

	// The sensitivity ceiling.
	f.setPolicy(func(p *record.Policy) { p.MaxSensitivity = "public" })
	f.call(t, "guard-verdict", "arch-a1")
	f.settle(t)
	if n := f.rows(t, `true`); n != before+1 || f.rec.Stats().SkippedSensitivity != 1 {
		t.Errorf("a call above the ceiling: rows %d skipped_sensitivity %d", n, f.rec.Stats().SkippedSensitivity)
	}
}

// TestRecordPruneBesideTheWriter is acceptance 4 of #677: the tenant's
// delete runs while calls of the tenant are recorded; afterwards no row
// names one of its scopes, and the control tenant's rows are all there.
//
// Each caller lets the recorder settle after every burst of calls. Callers
// on a clock (one call every 2 ms) filled the queue whenever the delete took
// longer than a second: the inserts wait for it, and the recorder drops what
// finds no room, as it is meant to. Bounded this way, all callers together
// never have more than half a queue waiting, on a host of any speed.
func TestRecordPruneBesideTheWriter(t *testing.T) {
	const callers, burst = 4, 32
	f := newFixture(t, record.Options{Slots: 2, MaxQueue: 2 * callers * burst})
	tt := f.tenant(t, "arch-pt", "arch-pt1", "arch-pt2")
	c := f.tenant(t, "arch-pc", "arch-pc1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{tt: true, c: true} })

	for range 20 {
		f.call(t, "guard-verdict", "arch-pt1", "arch-pt2")
	}
	f.settle(t)
	if n := f.rows(t, `scopes && ARRAY['arch-pt1','arch-pt2']`); n != 20 {
		t.Fatalf("before the prune: %d rows of the tenant, want 20", n)
	}
	// A row the recorder never settles ends the callers with its error.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var stop atomic.Bool
	var wg sync.WaitGroup
	var made atomic.Int64
	var control atomic.Int64
	for w := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; !stop.Load(); i++ {
				if w == callers-1 {
					f.call(t, "guard-verdict", "arch-pc1")
					control.Add(1)
				} else {
					f.call(t, "dream-eval", []string{"arch-pt1", "arch-pt2"}[i%2])
					made.Add(1)
				}
				if i%burst == burst-1 {
					if err := f.rec.Settle(ctx); err != nil {
						t.Error(err)
						return
					}
				}
			}
		}()
	}
	// The callers of the tenant are at work before the delete starts and
	// after it has ended.
	more := func(n int64) {
		for from := made.Load(); made.Load() < from+n && !t.Failed(); {
			time.Sleep(time.Millisecond)
		}
	}
	more(callers)
	before := made.Load()
	if err := store.PruneTenant(context.Background(), f.pool, tt, store.AuditStamp{}); err != nil {
		t.Fatalf("PruneTenant: %v", err)
	}
	beside := made.Load() - before
	more(callers)
	stop.Store(true)
	wg.Wait()
	f.settle(t)
	if n := f.rows(t, `scopes && ARRAY['arch-pt1','arch-pt2']`); n != 0 {
		t.Errorf("%d rows name a scope of the pruned tenant", n)
	}
	if dq := f.rec.Stats().DroppedQueue; dq != 0 {
		t.Fatalf("%d rows dropped for a full queue — the control count below means nothing", dq)
	}
	if n := f.rows(t, `scopes = ARRAY['arch-pc1']`); int64(n) != control.Load() {
		t.Errorf("control tenant: %d rows, want %d (one per call)", n, control.Load())
	}
	t.Logf("calls of the pruned tenant during the run: %d, %d of them beside the prune; stats %+v", made.Load(), beside, f.rec.Stats())
}

// TestRecordDatabaseGone is acceptance 6 of #677 for the database: with the
// pool closed the call returns what it returns without recording, and the
// loss is counted.
func TestRecordDatabaseGone(t *testing.T) {
	f := newFixture(t, record.Options{InsertTimeout: time.Second})
	a := f.tenant(t, "arch-g", "arch-g1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })
	record.Install(nil)
	without := f.call(t, "guard-verdict", "arch-g1")
	record.Install(f.rec)
	f.pool.Close()
	got := f.call(t, "guard-verdict", "arch-g1")
	f.settle(t)
	if !bytes.Equal(got, without) {
		t.Error("the answer differs from the one without recording")
	}
	if s := f.rec.Stats(); s.Failed != 1 || s.Recorded != 0 {
		t.Errorf("stats %+v, want 1 failed", s)
	}
}

// TestRecordKeepsTheWireAsItCame (#677, the archive blanks nothing): a
// backend that echoes the key it was sent into its answer's body and into
// a response header, and answers with headers no list names, one of them
// set twice — the row holds the request and the response byte for byte as
// they went and came, the key included, and every response header with all
// its values. The request's headers have their own column (#697,
// TestRecordRequestHeadersAtEachLevel); headers stays the response side.
func TestRecordKeepsTheWireAsItCame(t *testing.T) {
	const key = "sk-archive-echo-0123456789"
	f := newFixture(t, record.Options{})
	a := f.tenant(t, "arch-k", "arch-k1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Echo-Key", r.Header.Get("Authorization"))
		w.Header().Set("X-Backend-Arbitrary", "any value\tas sent")
		w.Header().Add("X-Twice", "first")
		w.Header().Add("X-Twice", "second")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprintf(w, `{"error":"bad key %q"}`, r.Header.Get("Authorization"))
	}))
	defer echo.Close()
	c := callarchive.NewCall("guard-verdict")
	c.Scopes, c.Sensitivity = []string{"arch-k1"}, "credentials"
	anchor(t, c)
	c.Inputs = json.RawMessage(`{"block":"the key is ` + key + `"}`)
	body := []byte(`{"messages":[{"role":"user","content":"the key is ` + key + `"}]}`)
	req, _ := http.NewRequestWithContext(callarchive.WithCall(context.Background(), c), http.MethodPost, echo.URL+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := httpx.DoRetryOnce(http.DefaultClient, req, body, httpx.WireOpenAIChat)
	if err != nil {
		t.Fatal(err)
	}
	answer, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !bytes.Contains(answer, []byte(key)) {
		t.Fatal("the backend did not echo the key — the test would prove nothing")
	}
	f.settle(t)
	var reqZ, respZ, inZ []byte
	var headersRaw []byte
	var status int
	if err := f.pool.QueryRow(context.Background(), `SELECT request_z, response_z, inputs_z, headers, status FROM context_call_archive`).
		Scan(&reqZ, &respZ, &inZ, &headersRaw, &status); err != nil {
		t.Fatal(err)
	}
	dec, _ := zstd.NewReader(nil)
	defer dec.Close()
	for name, col := range map[string]struct{ z, want []byte }{
		"request_z": {reqZ, body}, "response_z": {respZ, answer}, "inputs_z": {inZ, c.Inputs},
	} {
		raw, err := dec.DecodeAll(col.z, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(raw, col.want) {
			t.Errorf("%s is not the wire as it went: %s, want %s", name, raw, col.want)
		}
	}
	var headers map[string][]string
	if err := json.Unmarshal(headersRaw, &headers); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][]string{
		"X-Echo-Key":          {"Bearer " + key},
		"X-Backend-Arbitrary": {"any value\tas sent"},
		"X-Twice":             {"first", "second"},
		"Content-Type":        resp.Header.Values("Content-Type"),
		"Date":                resp.Header.Values("Date"),
	} {
		if !slices.Equal(headers[name], want) {
			t.Errorf("header %s = %q, want %q (row headers %v)", name, headers[name], want, headers)
		}
	}
	if len(headers) != len(resp.Header) {
		t.Errorf("row headers %v, want every header of the answer %v", headers, resp.Header)
	}
	if _, ok := headers["Authorization"]; ok {
		t.Error("a request header reached the response side")
	}
	if status != 401 {
		t.Errorf("status %d, want 401", status)
	}
}

// TestRecordBudgetAndRetention is acceptance 7 of #677: a burst between two
// janitor runs stays within the pipeline's share; a chunk past the
// retention is dropped, and the strata it held the last row of are counted.
func TestRecordBudgetAndRetention(t *testing.T) {
	f := newFixture(t, record.Options{})
	ctx := context.Background()
	a := f.tenant(t, "arch-j", "arch-j1")
	f.setPolicy(func(p *record.Policy) {
		p.Tenants = map[string]bool{a: true}
		p.MaxBytes, p.PipelineShare = 6000, 0.5
	})
	for range 200 {
		f.call(t, "guard-verdict", "arch-j1")
	}
	f.settle(t)
	var gv, total int64
	if err := f.pool.QueryRow(ctx, `SELECT coalesce(sum(stored_bytes) FILTER (WHERE pipeline = 'guard-verdict'),0), coalesce(sum(stored_bytes),0) FROM context_call_archive`).Scan(&gv, &total); err != nil {
		t.Fatal(err)
	}
	if gv > 3000 || gv == 0 {
		t.Errorf("guard-verdict holds %d B after the burst, want above 0 and at most its share 3000", gv)
	}
	if f.rec.Stats().SkippedBudget == 0 {
		t.Error("the burst skipped nothing for the budget")
	}
	// The other pipeline still has its own room.
	f.call(t, "dream-eval", "arch-j1")
	f.settle(t)
	if n := f.rows(t, `pipeline = 'dream-eval'`); n != 1 {
		t.Errorf("dream-eval rows %d, want 1: one pipeline's burst took the other's room", n)
	}

	// Retention: a row of 40 days ago (inserted with its old time: the
	// writer stamps the call's start, never a past day) of a stratum no
	// newer row has.
	if _, err := f.pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, prompt_version, scopes, status, stored_bytes)
	  VALUES (now() - interval '40 days', 'guard-verdict', 'old-version', ARRAY['arch-j1'], 200, 10)`); err != nil {
		t.Fatal(err)
	}
	f.setPolicy(func(p *record.Policy) { p.RetentionDays = 30 })
	if err := f.rec.Janitor(ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.rows(t, `created_at < now() - interval '30 days'`); n != 0 {
		t.Errorf("%d rows past the retention after the janitor", n)
	}
	s := f.rec.Stats()
	if s.ChunksDropped != 1 || s.StrataLost != 1 || s.Oldest == nil || s.Bytes != gv+f.sum(t, `pipeline = 'dream-eval'`) {
		t.Errorf("janitor stats %+v", s)
	}
}

// TestJanitorRetentionPastADuration is #698 point 5: a retention of more
// days than a time.Duration holds keeps every row. The product used to wrap
// from 106752 days on, the cutoff lay in the future, and the run dropped
// every chunk, the newest included.
func TestJanitorRetentionPastADuration(t *testing.T) {
	f := newFixture(t, record.Options{})
	a := f.tenant(t, "arch-rd", "arch-rd1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })
	f.insertOld(t, 40*24*time.Hour, 1, 10, "arch-rd1")
	f.call(t, "guard-verdict", "arch-rd1")
	f.settle(t)
	for _, days := range []int{106751, 106752, math.MaxInt} {
		f.setPolicy(func(p *record.Policy) { p.RetentionDays = days })
		if err := f.rec.Janitor(context.Background()); err != nil {
			t.Fatal(err)
		}
		if n, s := f.rows(t, `true`), f.rec.Stats(); n != 2 || s.ChunksDropped != 0 {
			t.Fatalf("archive.retention_days %d: %d rows, %d chunks dropped; want both rows and none dropped", days, n, s.ChunksDropped)
		}
	}
}

func (f *fixture) sum(t *testing.T, where string) int64 {
	t.Helper()
	var n int64
	if err := f.pool.QueryRow(context.Background(), `SELECT coalesce(sum(stored_bytes),0) FROM context_call_archive WHERE `+where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *fixture) block(t *testing.T, scope, category, title string) string {
	t.Helper()
	b, err := store.UpsertBlock(context.Background(), f.pool, category, title, "content of "+title, nil, nil, scope, true, store.SensitivityWrite{}, "")
	if err != nil {
		t.Fatal(err)
	}
	return b.ID
}

func purge(t *testing.T, pool *pgxpool.Pool, scope string, filter store.PurgeFilter) *store.PurgeResult {
	t.Helper()
	ctx := context.Background()
	dry, err := store.PurgeScope(ctx, pool, store.PurgeQuery{Scope: scope, AllTenants: true, Filter: filter})
	if err != nil {
		t.Fatal(err)
	}
	n := dry.Counted.Blocks
	res, err := store.PurgeScope(ctx, pool, store.PurgeQuery{Scope: scope, AllTenants: true, Filter: filter, ConfirmBlocks: &n})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// TestRecordScopePurgeTakesTheRows: a scope purge (store.PurgeScope, the
// production path of manage purge) takes, in the same run, every archive row
// that showed a block it deleted — a filtered purge only those, an unfiltered
// one all of the scope's —, and a call whose block a purge deleted before its
// row was written writes none (the writer holds the blocks it names).
func TestRecordScopePurgeTakesTheRows(t *testing.T) {
	f := newFixture(t, record.Options{})
	a := f.tenant(t, "arch-pu", "arch-pu1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })
	keep := f.block(t, "arch-pu1", "keep", "kept block")
	drop := f.block(t, "arch-pu1", "drop", "dropped block")
	f.callShowing(t, "guard-verdict", []string{keep}, "arch-pu1")
	f.callShowing(t, "guard-verdict", []string{drop}, "arch-pu1")
	f.callShowing(t, "guard-verdict", []string{keep, drop}, "arch-pu1")
	// A call whose prompt shows no block (a query's translation, #680),
	// anchored by its caller's home scope.
	f.call(t, "guard-verdict", "arch-pu1")
	f.settle(t)
	if n := f.rows(t, `true`); n != 4 {
		t.Fatalf("rows before the purge %d, want 4", n)
	}

	res := purge(t, f.pool, "arch-pu1", store.PurgeFilter{Category: "drop"})
	if res.Deleted == nil || res.Deleted.Blocks != 1 || res.Deleted.CallArchive != 2 {
		t.Fatalf("filtered purge deleted %+v, want 1 block and the 2 rows that showed it", res.Deleted)
	}
	if n := f.rows(t, `true`); n != 2 || f.rows(t, `block_ids = ARRAY[$1::uuid]`, keep) != 1 || f.rows(t, `block_ids IS NULL`) != 1 {
		t.Errorf("after the filtered purge %d rows, want the one of the kept block and the one that shows no block", n)
	}

	// A call whose block is gone by the time its row is written writes none.
	gone := f.block(t, "arch-pu1", "drop", "gone block")
	purge(t, f.pool, "arch-pu1", store.PurgeFilter{Category: "drop"})
	f.callShowing(t, "guard-verdict", []string{keep, gone}, "arch-pu1")
	f.settle(t)
	if n := f.rows(t, `true`); n != 2 || f.rec.Stats().SkippedGone != 1 {
		t.Errorf("a call that showed a purged block: rows %d skipped_gone %d, want 2 and 1", n, f.rec.Stats().SkippedGone)
	}

	// The whole scope: the row of the kept block and the one without a block.
	res = purge(t, f.pool, "arch-pu1", store.PurgeFilter{})
	if res.Deleted == nil || res.Deleted.CallArchive != 2 || f.rows(t, `true`) != 0 {
		t.Errorf("unfiltered purge deleted %+v, %d rows left — want the last two rows gone", res.Deleted, f.rows(t, `true`))
	}
}

// TestRecordClearOfATenant: store.ClearCallArchive (manage
// call-archive-clear) empties a tenant's rows; an opt-out alone deletes
// nothing.
func TestRecordClearOfATenant(t *testing.T) {
	f := newFixture(t, record.Options{})
	a := f.tenant(t, "arch-cl", "arch-cl1")
	b := f.tenant(t, "arch-cl-b", "arch-cl2")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true, b: true} })
	f.call(t, "guard-verdict", "arch-cl1")
	f.call(t, "guard-verdict", "arch-cl2")
	f.settle(t)
	f.setting(t, "arch-cl1", "true")
	f.call(t, "guard-verdict", "arch-cl1")
	f.settle(t)
	if n := f.rows(t, `scopes = ARRAY['arch-cl1']`); n != 1 {
		t.Fatalf("after the opt-out %d rows of the tenant, want its one old row (the opt-out deletes nothing)", n)
	}
	n, err := store.ClearCallArchive(context.Background(), f.pool, store.ArchiveClear{Scopes: []string{"arch-cl1"}})
	if err != nil || n.Rows != 1 || f.rows(t, `true`) != 1 || f.rows(t, `scopes = ARRAY['arch-cl2']`) != 1 {
		t.Errorf("clear: %d (err %v), %d rows left, want 1 deleted and B's row kept", n.Rows, err, f.rows(t, `true`))
	}
}

// insertOld puts n rows of pipeline into the archive at created_at = ago
// before now, with the writer's shape and stored_bytes each (the writer
// stamps a call's start, never a past day: old rows need a fixture). The
// counters of the insert (pg_stat_all_tables, what a janitor run compares)
// are flushed when it returns (#698 point 16): a session can keep them back
// for seconds, and a run that sees them only at its second look reads the
// chunk again.
func (f *fixture) insertOld(t *testing.T, ago time.Duration, n, stored int, scope string) {
	t.Helper()
	ctx := context.Background()
	conn, err := f.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `INSERT INTO context_call_archive (created_at, call_id, pipeline, scopes, request_z, stored_bytes)
	  SELECT now() - $1::interval, uuidv7(), 'dream-eval', ARRAY[$4::text], decode(repeat(md5(g::text), 24), 'hex'), $3
	    FROM generate_series(1, $2) g`, ago.String(), n, stored, scope); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
		t.Fatal(err)
	}
}

// TestJanitorReadsYoungAndChangedChunks (review F7 of #689): with
// archive.retention_days 0 nothing is dropped, and a janitor run reads only
// the young chunks and the chunks whose counters moved since its last read;
// the budget's sum stays the table's.
func TestJanitorReadsYoungAndChangedChunks(t *testing.T) {
	f := newFixture(t, record.Options{})
	ctx := context.Background()
	a := f.tenant(t, "arch-jc", "arch-jc1", "arch-jc-old")
	f.setPolicy(func(p *record.Policy) {
		p.Tenants = map[string]bool{a: true}
		p.RetentionDays, p.MaxBytes = 0, 100<<30
	})
	// The writer's first row measures the table (ensureMeasured), here while
	// it is empty: the janitor's first run finds every chunk unread.
	f.call(t, "guard-verdict", "arch-jc1")
	f.settle(t)
	f.insertOld(t, 10*24*time.Hour, 100, 1000, "arch-jc1")
	f.insertOld(t, 20*24*time.Hour, 100, 1000, "arch-jc1")
	f.insertOld(t, 40*24*time.Hour, 50, 1000, "arch-jc-old")
	total := f.sum(t, `true`)

	if err := f.rec.Janitor(ctx); err != nil {
		t.Fatal(err)
	}
	s := f.rec.Stats()
	if s.Chunks != 4 || s.ChunksRead != 4 || s.Bytes != total || s.ChunksDropped != 0 {
		t.Fatalf("first run: %+v, want 4 chunks read, bytes %d, none dropped", s, total)
	}
	if err := f.rec.Janitor(ctx); err != nil {
		t.Fatal(err)
	}
	if s := f.rec.Stats(); s.ChunksRead != 1 || s.Bytes != total {
		t.Errorf("second run read %d chunks (want only today's), bytes %d want %d", s.ChunksRead, s.Bytes, total)
	}

	// A clear in the oldest chunk moves its counters: a later run reads it
	// again and the sum follows.
	if _, err := store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{Scopes: []string{"arch-jc-old"}}); err != nil {
		t.Fatal(err)
	}
	want := total - 50*1000
	deadline := time.Now().Add(15 * time.Second)
	for {
		if err := f.rec.Janitor(ctx); err != nil {
			t.Fatal(err)
		}
		if s := f.rec.Stats(); s.Bytes == want {
			if s.ChunksRead < 2 {
				t.Errorf("the run that saw the clear read %d chunks", s.ChunksRead)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("bytes %d, want %d after the clear (the changed chunk was not read again)", f.rec.Stats().Bytes, want)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if s := f.rec.Stats(); s.ChunksDropped != 0 {
		t.Errorf("retention 0 dropped %d chunks", s.ChunksDropped)
	}
}

// move puts block id into scope to (store.UpdateBlock, the production path
// of a scope move).
func (f *fixture) move(t *testing.T, id, from, to string) {
	t.Helper()
	if _, _, err := store.UpdateBlock(context.Background(), f.pool, id, store.UpdateBlockData{Scope: &to}, []string{from, to}); err != nil {
		t.Fatalf("move %s to %s: %v", id, to, err)
	}
}

// TestRecordHardDeleteTakesTheRowsOfAMovedBlock (review of #689, bot Nr.
// 22): a block recorded in one scope and moved to another before its hard
// delete takes its archive rows with it — through a scope purge of the
// scope it moved to (counted in deleted.call_archive) and through the delete
// of the tenant it moved to, whatever scope the row names.
func TestRecordHardDeleteTakesTheRowsOfAMovedBlock(t *testing.T) {
	f := newFixture(t, record.Options{})
	ctx := context.Background()
	a := f.tenant(t, "arch-mv", "arch-mv1", "arch-mv2")
	b := f.tenant(t, "arch-mv-b", "arch-mv-b1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true, b: true} })

	// Within a tenant: recorded in mv1, moved to mv2, mv2 purged.
	x := f.block(t, "arch-mv1", "moved", "moved block")
	stay := f.block(t, "arch-mv1", "kept", "kept block")
	f.callShowing(t, "guard-verdict", []string{x, stay}, "arch-mv1")
	f.callShowing(t, "guard-verdict", []string{stay}, "arch-mv1")
	f.settle(t)
	f.move(t, x, "arch-mv1", "arch-mv2")
	res := purge(t, f.pool, "arch-mv2", store.PurgeFilter{})
	if res.Deleted == nil || res.Deleted.Blocks != 1 || res.Deleted.CallArchive != 1 {
		t.Errorf("purge of the scope the block moved to deleted %+v, want 1 block and its 1 row", res.Deleted)
	}
	if n := f.rows(t, `block_ids @> ARRAY[$1::uuid]`, x); n != 0 {
		t.Errorf("%d rows still show the purged block", n)
	}
	if n := f.rows(t, `block_ids = ARRAY[$1::uuid]`, stay); n != 1 {
		t.Errorf("the row of the kept block: %d, want 1", n)
	}

	// Across tenants: recorded in A's scope, moved into B's, B deleted.
	y := f.block(t, "arch-mv1", "moved", "block that changes tenant")
	f.callShowing(t, "guard-verdict", []string{y}, "arch-mv1")
	f.settle(t)
	f.move(t, y, "arch-mv1", "arch-mv-b1")
	if err := store.PruneTenant(ctx, f.pool, b, store.AuditStamp{}); err != nil {
		t.Fatal(err)
	}
	if n := f.rows(t, `block_ids @> ARRAY[$1::uuid]`, y); n != 0 {
		t.Errorf("%d rows still show the block the tenant delete took", n)
	}
	if n := f.rows(t, `block_ids = ARRAY[$1::uuid]`, stay); n != 1 {
		t.Errorf("the tenant delete took a row of another tenant's block: %d left, want 1", n)
	}
}

// TestRecordHomeScopeGivenToAnotherTenant is #698 point 11, closed with
// #680: a request-bound call whose prompt shows no block is held to its
// tenant by the caller's home scope and tenant. Tenant A's call begins, A is
// deleted and its scope's name is given to tenant B — both listed — before
// the row reaches the writer: the row is not written under B. A call of B
// over the same scope after the hand-over is.
func TestRecordHomeScopeGivenToAnotherTenant(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, record.Options{})
	a := f.tenant(t, "arch-ha", "arch-ha1")
	b := f.tenant(t, "arch-hb", "arch-hb1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true, b: true} })

	begin := func(tenant string) httpx.TapAttempt {
		t.Helper()
		c := callarchive.NewCall("guard-verdict")
		c.Scopes, c.Sensitivity = []string{"arch-ha1"}, "internal"
		c.HomeScope, c.HomeTenant = "arch-ha1", tenant
		at := f.rec.Begin(callarchive.WithCall(ctx, c), httpx.WireOpenAIChat, "/v1/chat/completions", []byte(`{"messages":[{"role":"user","content":"a query of A"}]}`))
		if at == nil {
			t.Fatal("the call was not admitted")
		}
		return at
	}
	finish := func(at httpx.TapAttempt) {
		at.Sent(nil)
		if w := at.Response(http.StatusOK, nil); w != nil {
			_, _ = w.Write([]byte(`{"choices":[]}`))
		}
		at.Done(14, true)
	}

	inFlight := begin(a)
	if err := store.PruneTenant(ctx, f.pool, a, store.AuditStamp{}); err != nil {
		t.Fatalf("PruneTenant: %v", err)
	}
	if _, err := store.AssignTenantScope(ctx, f.pool, b, "arch-ha1", nil); err != nil {
		t.Fatalf("the scope's name to B: %v", err)
	}
	finish(inFlight)
	f.settle(t)
	if n := f.rows(t, `true`); n != 0 {
		t.Fatalf("%d row(s) of tenant A's call written under tenant B, which holds the scope's name now", n)
	}
	if s := f.rec.Stats(); s.SkippedTenant != 1 || s.Recorded != 0 {
		t.Errorf("stats %+v, want the call skipped for its tenant", s)
	}

	finish(begin(b))
	f.settle(t)
	if n := f.rows(t, `scopes = ARRAY['arch-ha1']`); n != 1 {
		t.Errorf("B's own call over the scope: %d rows, want 1", n)
	}
}
