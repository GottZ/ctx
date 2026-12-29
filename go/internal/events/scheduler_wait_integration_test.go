//go:build integration

package events

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/testdb"
)

// armStatementHold holds the first statement that contains match on its way to
// the database, the end of its context or not: an arm that needs longer to
// end than the shutdown gives it.
type armStatementHold struct {
	match         string
	once          sync.Once
	held, release chan struct{}
	ended         atomic.Bool
}

type armHeldKey struct{}

func (h *armStatementHold) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, h.match) {
		h.once.Do(func() {
			close(h.held)
			<-h.release
			ctx = context.WithValue(ctx, armHeldKey{}, true)
		})
	}
	return ctx
}

func (h *armStatementHold) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if ctx.Value(armHeldKey{}) != nil {
		h.ended.Store(true)
	}
}

// TestWaitJoinsTheArmsOfRun (issue #369, point 12): Wait returned with Run, and
// an arm could still be in a statement when ctxd settled the log queues and
// closed the pool. The overview arm stands in its first statement here when
// the shutdown comes: a Wait whose time ends goes on without it and names it,
// and a Wait with time left returns once it has ended.
func TestWaitJoinsTheArmsOfRun(t *testing.T) {
	_, dsn := testdb.SetupTestDBWithDSN(t)
	hold := &armStatementHold{match: "skip_reason = 'killed'", held: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(hold.release) })
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	pc.ConnConfig.Tracer = hold
	pool, err := pgxpool.NewWithConfig(context.Background(), pc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	t.Cleanup(release) // before the pool's close, which waits for the connection

	logs := &lockedBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	defer slog.SetDefault(prev)

	s := NewScheduler(pool, config.NewStore(config.Defaults()), backends.NewPool(pool, nil), StartupConfig{DSN: dsn, DreamEnabled: true, DreamParallelism: 2})
	s.SetBlocktypeRegistry(blocktype.NewRegistry())
	runCtx, stop := context.WithCancel(context.Background())
	defer stop()
	go s.Run(runCtx)
	select {
	case <-hold.held:
	case <-time.After(testdb.CommitHoldBound):
		t.Fatal("the overview arm did not reach its first statement")
	}
	stop()

	const left = "scheduler: arms still running"
	short, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s.Wait(short)
	if out := logs.String(); !strings.Contains(out, left) || !strings.Contains(out, `arms="[overview rebuild]"`) {
		t.Errorf("Wait gave up without naming the one arm that still ran:\n%s", out)
	}

	waited := make(chan struct{})
	go func() {
		defer close(waited)
		s.Wait(context.Background())
	}()
	release()
	select {
	case <-waited:
	case <-time.After(testdb.CommitHoldBound):
		t.Fatal("Wait did not return after the arm's statement had ended")
	}
	if !hold.ended.Load() {
		t.Error("Wait returned while the arm was still in its statement")
	}
	if n := strings.Count(logs.String(), left); n != 1 {
		t.Errorf("%d Waits named an arm left behind, want the first alone:\n%s", n, logs.String())
	}
}
