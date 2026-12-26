//go:build integration

package record_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/store"
)

// The rows of a call made for a /v1 consumer (#680 layer 4,
// callarchive.Call.Consumer) at the writer: the consumer's switch
// (record_bodies), its tenant and its scopes are read at the insert under a
// share lock on its row. Fixtures through the production writers
// (store.CreateConsumerWithKey, store.UpdateConsumer, store.PruneTenant).
//
//	go test -tags=integration ./internal/callarchive/record/ -run TestRecordConsumer -count=1 -v

// consumer creates a model consumer of tenant through the production path:
// scope its tenant scope ("" for none), records its record_bodies.
func (f *fixture) consumer(t *testing.T, tenant, label, scope string, records bool) string {
	t.Helper()
	spec := store.ModelConsumerSpec{TenantID: tenant, Label: label, AllModels: true, RecordBodies: records}
	if scope != "" {
		spec.TenantScope = &scope
	}
	c, _, _, err := store.CreateConsumerWithKey(context.Background(), f.pool, spec, nil, store.AuditStamp{})
	if err != nil {
		t.Fatalf("create consumer %s: %v", label, err)
	}
	return c.ID
}

// setRecords switches the consumer's record_bodies through the production
// update (store.UpdateConsumer: the row FOR UPDATE, then the UPDATE).
func (f *fixture) setRecords(t *testing.T, id string, on bool) {
	t.Helper()
	if _, err := store.UpdateConsumer(context.Background(), f.pool, id, store.ModelAccess{ServerAdmin: true},
		store.ModelConsumerPatch{RecordBodies: &on}, store.AuditStamp{}); err != nil {
		t.Fatalf("switch record_bodies to %v: %v", on, err)
	}
}

// consumerCall makes one model call for consumer k through the tap (a call
// context as callarchive.WithSite builds it for a /v1 request) and returns
// the answer; while, when not nil, runs after the answer's headers came and
// before its body is read and closed — inside the attempt.
func (f *fixture) consumerCall(t *testing.T, srv string, k callarchive.Consumer, while func()) []byte {
	t.Helper()
	c := callarchive.NewCall("gateway-chat")
	c.Sensitivity, c.Caller = "credentials", k.ID
	c.ForConsumer(k)
	c.Inputs = json.RawMessage(`{"role":"chat"}`)
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"from the consumer"}]}`)
	req, err := http.NewRequestWithContext(callarchive.WithCall(context.Background(), c), http.MethodPost, srv+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := httpx.DoRetryOnce(http.DefaultClient, req, body, httpx.WireOpenAIChatRaw)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if while != nil {
		while()
	}
	got, _ := io.ReadAll(resp.Body)
	return got
}

// TestRecordConsumerRowsAreTheConsumers: a row of a consumer's call names
// the consumer's tenant scope as the insert reads it — not the one the door
// read —, or every scope of its tenant for a consumer without one; a
// consumer that does not record, one that is gone and one whose tenant is
// not the door's write no row (skipped_consumer); a consumer of a tenant
// the archive does not list writes none (skipped_tenant), also when the
// call does not name the tenant (the translation of a recording).
func TestRecordConsumerRowsAreTheConsumers(t *testing.T) {
	f := newFixture(t, record.Options{})
	f.setPolicy(func(p *record.Policy) { p.Pipelines = map[string]bool{"gateway-chat": true} })
	a := f.tenant(t, "cons-a", "cons-a1", "cons-a2")
	b := f.tenant(t, "cons-b", "cons-b1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })
	scoped := f.consumer(t, a, "scoped", "cons-a1", true)
	wide := f.consumer(t, a, "wide", "", true)
	quiet := f.consumer(t, a, "quiet", "cons-a1", false)
	foreign := f.consumer(t, b, "foreign", "cons-b1", true)

	f.consumerCall(t, f.srv.URL, callarchive.Consumer{ID: scoped, Tenant: a, Scope: "cons-a1", Records: true}, nil)
	f.consumerCall(t, f.srv.URL, callarchive.Consumer{ID: wide, Tenant: a, Records: true}, nil)
	f.settle(t)
	if n := f.rows(t, `scopes = ARRAY['cons-a1'] AND pipeline = 'gateway-chat' AND block_ids IS NULL`); n != 1 {
		t.Errorf("the scoped consumer: %d rows under its tenant scope, want 1", n)
	}
	if n := f.rows(t, `scopes = ARRAY['cons-a1','cons-a2']`); n != 1 {
		t.Errorf("the consumer without a tenant scope: %d rows under every scope of its tenant, want 1", n)
	}

	// The door read another scope than the consumer holds at the insert: the
	// insert's reading names the row.
	f.consumerCall(t, f.srv.URL, callarchive.Consumer{ID: scoped, Tenant: a, Scope: "cons-a2", Records: true}, nil)
	f.settle(t)
	if n := f.rows(t, `scopes = ARRAY['cons-a1'] AND block_ids IS NULL`); n != 2 {
		t.Errorf("a stale tenant scope of the door: %d rows under the consumer's scope, want 2", n)
	}
	if n := f.rows(t, `scopes = ARRAY['cons-a2']`); n != 0 {
		t.Errorf("%d rows under the door's stale scope", n)
	}

	before := f.rec.Stats()
	f.consumerCall(t, f.srv.URL, callarchive.Consumer{ID: quiet, Tenant: a, Scope: "cons-a1", Records: true}, nil)
	f.consumerCall(t, f.srv.URL, callarchive.Consumer{ID: "01900000-0000-7000-8000-00000000dead", Tenant: a, Records: true}, nil)
	f.consumerCall(t, f.srv.URL, callarchive.Consumer{ID: foreign, Tenant: a, Scope: "cons-a1", Records: true}, nil)
	f.consumerCall(t, f.srv.URL, callarchive.Consumer{ID: foreign, Tenant: b, Scope: "cons-b1", Records: true}, nil)
	f.consumerCall(t, f.srv.URL, callarchive.Consumer{ID: foreign, Records: true}, nil)
	f.settle(t)
	s := f.rec.Stats()
	if got := s.SkippedConsumer - before.SkippedConsumer; got != 3 {
		t.Errorf("skipped_consumer +%d, want 3 (off, gone, another tenant than the door's)", got)
	}
	if got := s.SkippedTenant - before.SkippedTenant; got != 2 {
		t.Errorf("skipped_tenant +%d, want 2 (an unlisted tenant, named by the door and not)", got)
	}
	if n := f.rows(t, `true`); n != 3 {
		t.Errorf("%d rows in all, want 3", n)
	}
}

// heldBackend answers after hold is closed (the attempt is in flight until
// then).
func heldBackend(t *testing.T, hold <-chan struct{}) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-hold:
		case <-r.Context().Done():
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"late"}}]}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestRecordConsumerSwitchOffDuringTheCall is acceptance 4 of #680 at the
// writer: record_bodies switched off through the production update while
// the attempt is in flight (its Begin admitted it) leaves no row; switched
// on again, the next call writes one.
func TestRecordConsumerSwitchOffDuringTheCall(t *testing.T) {
	f := newFixture(t, record.Options{})
	a := f.tenant(t, "cons-s", "cons-s1")
	f.setPolicy(func(p *record.Policy) {
		p.Tenants, p.Pipelines = map[string]bool{a: true}, map[string]bool{"gateway-chat": true}
	})
	id := f.consumer(t, a, "switch", "cons-s1", true)
	k := callarchive.Consumer{ID: id, Tenant: a, Scope: "cons-s1", Records: true}
	hold := make(chan struct{})
	srv := heldBackend(t, hold)
	f.consumerCall(t, srv.URL, k, func() {
		f.setRecords(t, id, false)
		close(hold)
	})
	f.settle(t)
	if n := f.rows(t, `true`); n != 0 {
		t.Errorf("switched off during the call: %d rows, want 0", n)
	}
	if s := f.rec.Stats(); s.SkippedConsumer != 1 || s.Recorded != 0 {
		t.Errorf("stats %+v, want one skipped_consumer", s)
	}
	f.setRecords(t, id, true)
	f.consumerCall(t, f.srv.URL, k, nil)
	f.settle(t)
	if n := f.rows(t, `true`); n != 1 {
		t.Errorf("switched on again: %d rows, want 1", n)
	}
}

// waitingOn waits until a statement of the test database that matches like
// waits for a lock (pg_stat_activity), and fails the test after 10 s.
func (f *fixture) waitingOn(t *testing.T, like string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !f.waits(t, like); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no statement like %q waits for a lock", like)
		}
	}
}

// waits reports whether such a statement waits for a lock now.
func (f *fixture) waits(t *testing.T, like string) bool {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*)::int FROM pg_stat_activity
	  WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE $1`, like).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

// archiveScopeGate holds the archive gate of scope exclusively in a
// transaction of its own (store's waitArchiveScope takes the same lock, a
// purge's), so that the insert of a row without block ids naming scope
// waits for it — after its first lock, the consumer's row. release commits.
func (f *fixture) archiveScopeGate(t *testing.T, scope string) (release func()) {
	t.Helper()
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('ctx:archive-scope'), hashtext($1::text))`, scope); err != nil {
		t.Fatal(err)
	}
	done := false
	release = func() {
		if !done {
			done = true
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Cleanup(release)
	return release
}

// TestRecordConsumerSwitchAndInsertInFlight orders the switch against an
// insert that is running (acceptance 4: no row after the switch), both
// through the production update (store.UpdateConsumerChecked). A switch
// that holds the consumer's archive gate (stopped in the update's check,
// not yet committed) when an insert reaches the gate: the insert waits
// and, after the commit, reads the switch off — no row. An insert that
// holds the gate (stopped behind a purge's scope gate) when the update
// starts: the update waits until the row is committed — the row is there,
// and it came before the switch. Neither waits on the consumer's row: a
// key rotation goes through beside the waiting insert.
func TestRecordConsumerSwitchAndInsertInFlight(t *testing.T) {
	f := newFixture(t, record.Options{InsertTimeout: 15 * time.Second})
	a := f.tenant(t, "cons-r", "cons-r1")
	f.setPolicy(func(p *record.Policy) {
		p.Tenants, p.Pipelines = map[string]bool{a: true}, map[string]bool{"gateway-chat": true}
	})
	id := f.consumer(t, a, "race", "cons-r1", true)
	k := callarchive.Consumer{ID: id, Tenant: a, Scope: "cons-r1", Records: true}
	ctx := context.Background()

	// The switch first.
	paused, resume := make(chan struct{}), make(chan struct{})
	var resumed sync.Once
	t.Cleanup(func() { resumed.Do(func() { close(resume) }) })
	switched := make(chan error, 1)
	go func() {
		off := false
		_, err := store.UpdateConsumerChecked(ctx, f.pool, id, store.ModelAccess{ServerAdmin: true},
			store.ModelConsumerPatch{RecordBodies: &off}, func(store.ModelConsumer) error {
				close(paused)
				<-resume
				return nil
			}, store.AuditStamp{})
		switched <- err
	}()
	<-paused
	f.consumerCall(t, f.srv.URL, k, nil)
	f.waitingOn(t, "%pg_advisory_xact_lock_shared(hashtext('ctx:archive-consumer')%")
	resumed.Do(func() { close(resume) })
	if err := <-switched; err != nil {
		t.Fatal(err)
	}
	f.settle(t)
	if n := f.rows(t, `true`); n != 0 {
		t.Errorf("an insert behind an uncommitted switch-off: %d rows, want 0", n)
	}
	if s := f.rec.Stats(); s.SkippedConsumer != 1 {
		t.Errorf("stats %+v, want one skipped_consumer", s)
	}

	// The insert first.
	f.setRecords(t, id, true)
	release := f.archiveScopeGate(t, "cons-r1")
	f.consumerCall(t, f.srv.URL, k, nil)
	f.waitingOn(t, "%pg_advisory_xact_lock_shared(hashtext('ctx:archive-scope')%")
	// A key rotation of the consumer does not wait for the insert.
	rotated := make(chan error, 1)
	go func() {
		_, _, err := store.RotateKey(context.Background(), f.pool, id, store.ModelAccess{ServerAdmin: true}, 0, nil, store.AuditStamp{})
		rotated <- err
	}()
	select {
	case err := <-rotated:
		if err != nil {
			t.Fatalf("key rotation beside an insert: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a key rotation waited for an insert of the consumer's archive row")
	}
	go func() {
		off := false
		_, err := store.UpdateConsumer(context.Background(), f.pool, id, store.ModelAccess{ServerAdmin: true},
			store.ModelConsumerPatch{RecordBodies: &off}, store.AuditStamp{})
		switched <- err
	}()
	f.waitingOn(t, "%pg_advisory_xact_lock(hashtext('ctx:archive-consumer')%")
	select {
	case err := <-switched:
		t.Fatalf("the switch committed while an insert held the consumer's row (err %v)", err)
	case <-time.After(200 * time.Millisecond):
	}
	release()
	if err := <-switched; err != nil {
		t.Fatal(err)
	}
	if n := f.rows(t, `true`); n != 1 {
		t.Errorf("an insert ahead of the switch: %d rows when the switch committed, want 1", n)
	}
	f.settle(t)
	if s := f.rec.Stats(); s.Recorded != 1 {
		t.Errorf("stats %+v, want one recorded", s)
	}
}

// TestRecordConsumerPruneBesideAnInsertInFlight: the insert of a
// consumer's row holds the consumer's archive gate, never its row; a tenant
// delete that deletes the tenant's consumers while such an insert waits
// behind a scope gate ends without waiting for it, and the insert then
// reads the tenant gone at its run gate and writes nothing.
func TestRecordConsumerPruneBesideAnInsertInFlight(t *testing.T) {
	f := newFixture(t, record.Options{InsertTimeout: 15 * time.Second})
	a := f.tenant(t, "cons-p", "cons-p1")
	f.setPolicy(func(p *record.Policy) {
		p.Tenants, p.Pipelines = map[string]bool{a: true}, map[string]bool{"gateway-chat": true}
	})
	id := f.consumer(t, a, "prune", "cons-p1", true)
	release := f.archiveScopeGate(t, "cons-p1")
	f.consumerCall(t, f.srv.URL, callarchive.Consumer{ID: id, Tenant: a, Scope: "cons-p1", Records: true}, nil)
	f.waitingOn(t, "%pg_advisory_xact_lock_shared(hashtext('ctx:archive-scope')%")
	pruned := make(chan error, 1)
	go func() { pruned <- store.PruneTenant(context.Background(), f.pool, a, store.AuditStamp{}) }()
	select {
	case err := <-pruned:
		if err != nil {
			var pgErr interface{ SQLState() string }
			if errors.As(err, &pgErr) {
				t.Fatalf("PruneTenant: %v (SQLSTATE %s)", err, pgErr.SQLState())
			}
			t.Fatalf("PruneTenant: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the tenant delete did not end beside the insert")
	}
	release()
	f.settle(t)
	if n := f.rows(t, `true`); n != 0 {
		t.Errorf("%d rows of the deleted tenant", n)
	}
	if s := f.rec.Stats(); s.SkippedTenant != 1 || s.Failed != 0 {
		t.Errorf("stats %+v, want one skipped_tenant and no failure", s)
	}
}

// TestRecordConsumerWithoutTenantScopeFollowsItsTenant: the row of a
// consumer without a tenant scope names the scopes its tenant holds at the
// insert; a clear of any one of them takes it, and a tenant that holds no
// scope gets no row.
func TestRecordConsumerWithoutTenantScopeFollowsItsTenant(t *testing.T) {
	f := newFixture(t, record.Options{})
	a := f.tenant(t, "cons-w", "cons-w1", "cons-w2")
	e := f.tenant(t, "cons-e")
	f.setPolicy(func(p *record.Policy) {
		p.Tenants, p.Pipelines = map[string]bool{a: true, e: true}, map[string]bool{"gateway-chat": true}
	})
	wide := f.consumer(t, a, "wide", "", true)
	empty := f.consumer(t, e, "empty", "", true)
	f.consumerCall(t, f.srv.URL, callarchive.Consumer{ID: wide, Tenant: a, Records: true}, nil)
	f.settle(t) // the insert reads the tenant's scopes: the first row is written before the third scope comes
	if _, err := store.AssignTenantScope(context.Background(), f.pool, a, "cons-w3", nil); err != nil {
		t.Fatal(err)
	}
	f.consumerCall(t, f.srv.URL, callarchive.Consumer{ID: wide, Tenant: a, Records: true}, nil)
	f.consumerCall(t, f.srv.URL, callarchive.Consumer{ID: empty, Tenant: e, Records: true}, nil)
	f.settle(t)
	var scopes [][]string
	rows, err := f.pool.Query(context.Background(), `SELECT scopes FROM context_call_archive ORDER BY created_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	scopes, err = pgx.CollectRows(rows, pgx.RowTo[[]string])
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"cons-w1", "cons-w2"}, {"cons-w1", "cons-w2", "cons-w3"}}
	if len(scopes) != 2 || !slices.Equal(scopes[0], want[0]) || !slices.Equal(scopes[1], want[1]) {
		t.Errorf("rows' scopes %v, want %v (no row for a tenant without a scope)", scopes, want)
	}
	if s := f.rec.Stats(); s.SkippedTenant != 1 {
		t.Errorf("stats %+v, want one skipped_tenant (a tenant without a scope)", s)
	}
	if n, err := store.ClearCallArchive(context.Background(), f.pool, store.ArchiveClear{Scopes: []string{"cons-w2"}}); err != nil || n.Rows != 2 {
		t.Errorf("a clear of one of the tenant's scopes took %d rows (err %v), want 2", n.Rows, err)
	}
}
