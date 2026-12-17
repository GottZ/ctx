package backends

// A self-loop proof and its take-back are bound to the configuration of the
// row the call was made under (#655, points 1 and 2; CodeRabbit on #654):
// the wire site's hop target carries the row's loop fingerprint
// (HopTarget → fedhop.Target.Config), fedhop.Observe hands it to the pool,
// and the pool applies a mark or a take-back only while the row still has
// that configuration; the reload that changes a row's origin or provider
// class drops its mark. Every row comes from Pool.Reload (the production
// read, over pgxmock), every answer goes through fedhop.Observe.

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v5"

	"github.com/GottZ/ctx/internal/fedhop"
)

// loopReloader is a pool over pgxmock: reload publishes the rows "r" at
// origin rHost (absent when rHost is "") and "other" through Pool.Reload.
type loopReloader struct {
	t    *testing.T
	mock pgxmock.PgxPoolIface
	p    *Pool
}

func newLoopReloader(t *testing.T) *loopReloader {
	t.Helper()
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mock.Close)
	return &loopReloader{t: t, mock: mock, p: NewPool(mock, nil)}
}

func (l *loopReloader) reload(rHost string) {
	l.t.Helper()
	cols := []string{"id", "name", "base_url", "protocol", "provider_class", "api_key_ref", "trust", "locality", "roles",
		"model_map", "timeouts", "num_ctx", "priority", "enabled", "extra_headers", "extra_body", "limits", "metadata", "scope"}
	rows := pgxmock.NewRows(cols)
	add := func(id, host string, prio int) {
		rows.AddRow(id, id, host, "openai", ProviderGeneric, nil, string(TrustFull), LocalityLAN, []string{RoleChat},
			[]byte(`{"default":{"model":"m"}}`), []byte(`{}`), nil, prio, true, []byte(`{}`), []byte(`{}`), []byte(`{}`), []byte(`{}`), GlobalScope)
	}
	add("other", "http://other:1", 10)
	if rHost != "" {
		add("r", rHost, 20)
	}
	l.mock.ExpectBeginTx(pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	l.mock.ExpectQuery(`FROM context_backends`).WillReturnRows(rows)
	l.mock.ExpectQuery(`FROM context_disable_profiles`).WillReturnRows(pgxmock.NewRows([]string{"id", "name", "label", "description", "active", "reserved", "scope"}))
	l.mock.ExpectQuery(`FROM context_disable_profile_backends`).WillReturnRows(pgxmock.NewRows([]string{"profile_id", "backend_id"}))
	l.mock.ExpectQuery(`FROM context_embed_models`).WillReturnRows(pgxmock.NewRows([]string{"model_key", "query_prefix", "document_prefix"}))
	l.mock.ExpectCommit()
	if err := l.p.Reload(context.Background()); err != nil {
		l.t.Fatal(err)
	}
}

// target is the hop target a wire call on row "r" of the current snapshot
// carries — the call goes out now.
func (l *loopReloader) target() fedhop.Target {
	l.t.Helper()
	for _, b := range l.p.Snapshot() {
		if b.ID == "r" {
			return b.HopTarget(fedhop.WireChat)
		}
	}
	l.t.Fatal("no row r in the snapshot")
	return fedhop.Target{}
}

// out reports whether row "r" is out of the chain.
func (l *loopReloader) out() bool {
	l.t.Helper()
	chain, err := l.p.Chain(RoleChat, SensPublic, "")
	if err != nil {
		l.t.Fatal(err)
	}
	return !slices.Contains(names(chain), "r")
}

var loopTestID = fedhop.NewIdentity("6f1c2c9e-4d0b-4a52-9a43-0c3f5e1d2b7a", []byte("this instance's key, 32 bytes!!!"))

func (l *loopReloader) ctx() context.Context {
	return fedhop.WithObserver(fedhop.WithIdentity(context.Background(), loopTestID), l.p)
}

// proof is the answer of a call on t that came back here: a 508 echoing one
// of this instance's own hop tokens.
func (l *loopReloader) proof(t fedhop.Target) {
	l.t.Helper()
	if err := fedhop.Observe(l.ctx(), t, http.StatusLoopDetected, http.Header{fedhop.HeaderLoopToken: {loopTestID.MintToken()}}); err != nil {
		l.t.Fatal(err)
	}
}

// served is a 2xx answer of a call on t that names no instance.
func (l *loopReloader) served(t fedhop.Target) {
	l.t.Helper()
	if err := fedhop.Observe(l.ctx(), t, http.StatusOK, http.Header{}); err != nil {
		l.t.Fatal(err)
	}
}

// Point 1, the mark: the row's origin is corrected from A to B while a call
// to A is in flight; A's late self-loop answer does not take the corrected
// row out.
func TestSelfLoopProofOfAnEarlierConfigurationIsIgnored(t *testing.T) {
	l := newLoopReloader(t)
	l.reload("http://a:1")
	inFlight := l.target()
	l.reload("http://b:1")
	l.proof(inFlight)
	if l.out() {
		t.Fatal("the self-loop answer of a call to the row's old origin took the corrected row out of the chain")
	}
	// The proof of a call under the row's configuration still marks it.
	l.proof(l.target())
	if !l.out() {
		t.Fatal("a self-loop answer of the row as it is did not take it out")
	}
}

// Point 1, the take-back: a late success of a call made under A does not
// clear the mark the row earned under B.
func TestSelfLoopLateSuccessOfAnEarlierConfigurationKeepsTheMark(t *testing.T) {
	l := newLoopReloader(t)
	l.reload("http://a:1")
	inFlight := l.target()
	l.reload("http://b:1")
	l.proof(l.target())
	if !l.out() {
		t.Fatal("setup: the proof under B did not mark the row")
	}
	l.served(inFlight)
	if !l.out() {
		t.Fatal("the late success of a call to the row's old origin took back the mark of its new one")
	}
	l.served(l.target())
	if l.out() {
		t.Fatal("a success of the row as it is did not take the mark back")
	}
}

// Point 2: the reload that changes the row drops its mark — a row moved from
// A to B and back to a repaired A within the hold is in the chain, and a row
// that leaves the table and comes back does not bring its mark along. An
// unchanged reload keeps the mark.
func TestSelfLoopMarkIsDroppedAtTheConfigurationChange(t *testing.T) {
	l := newLoopReloader(t)
	l.reload("http://a:1")
	l.proof(l.target())
	l.reload("http://a:1")
	if !l.out() {
		t.Fatal("an unchanged reload took the mark back")
	}
	l.reload("http://b:1")
	if l.out() {
		t.Fatal("the row moved to B is still out")
	}
	l.reload("http://a:1")
	if l.out() {
		t.Fatal("the row moved back to A is out again without a new proof")
	}
	l.proof(l.target())
	l.reload("")
	l.reload("http://a:1")
	if l.out() {
		t.Fatal("a row that left the table and came back brought its mark along")
	}
}

// The look at the row and the mark are one step against the reload's drop:
// self-loop answers of calls made under A that race a reload to B leave no
// mark of A behind, so the row moved back to A is in the chain. Without that
// step a mark written after the drop survives under A and takes the row out
// again (go test -race -count=N).
func TestSelfLoopProofRacingTheReloadLeavesNoOldMark(t *testing.T) {
	for round := 0; round < 50; round++ {
		l := newLoopReloader(t)
		l.reload("http://a:1")
		inFlight := l.target()
		var stop atomic.Bool
		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !stop.Load() {
					_ = fedhop.Observe(l.ctx(), inFlight, http.StatusLoopDetected, http.Header{fedhop.HeaderLoopToken: {loopTestID.MintToken()}})
				}
			}()
		}
		l.reload("http://b:1")
		stop.Store(true)
		wg.Wait()
		l.reload("http://a:1")
		if l.out() {
			t.Fatalf("round %d: a self-loop answer of a call under A, observed while the row moved to B, left a mark that took the row out again when it came back to A", round)
		}
	}
}
