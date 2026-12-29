//go:build integration

package testdb

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SettingWatch reads one server setting on the connection of every watched
// statement, right after the statement: inside its transaction when it runs in
// one. That is the value the statement ran with, and a value SET LOCAL left on
// the session, or did not set at all, shows here.
type SettingWatch struct {
	name  string
	match func(sql string) bool

	mu     sync.Mutex
	values []string
	pids   []uint32
	before func()
}

// WatchSetting returns a pool on the database of pool with at most conns
// connections, and the watch over its statements match names. With one
// connection a read after a statement asks the very session the statement ran
// on (PIDs). The pool is closed when the test ends.
func WatchSetting(t testing.TB, pool *pgxpool.Pool, conns int32, name string, match func(sql string) bool) (*pgxpool.Pool, *SettingWatch) {
	t.Helper()
	w := &SettingWatch{name: name, match: match}
	cfg := pool.Config() // a copy: the caller's pool keeps its parameters
	cfg.MaxConns, cfg.MinConns = conns, 0
	cfg.ConnConfig.Tracer = w
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("testdb: watched pool: %v", err)
	}
	t.Cleanup(p.Close)
	return p, w
}

// Take returns the values read so far, in statement order, and forgets them.
func (w *SettingWatch) Take() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	v := slices.Clone(w.values)
	w.values = nil
	return v
}

// PIDs returns the server processes the watched statements ran on.
func (w *SettingWatch) PIDs() []uint32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.pids)
}

// BeforeNext runs f once, before the next watched statement is sent.
func (w *SettingWatch) BeforeNext(f func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.before = f
}

type watchedKey struct{}

// TraceQueryStart marks a watched statement for TraceQueryEnd.
func (w *SettingWatch) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !w.match(data.SQL) {
		return ctx
	}
	w.mu.Lock()
	f := w.before
	w.before = nil
	w.mu.Unlock()
	if f != nil {
		f()
	}
	return context.WithValue(ctx, watchedKey{}, true)
}

// TraceQueryEnd reads the setting: pgx calls it when the statement's result is
// read to its end, and the connection takes the next statement.
func (w *SettingWatch) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, _ pgx.TraceQueryEndData) {
	if ctx.Value(watchedKey{}) == nil {
		return
	}
	var v string
	if err := conn.QueryRow(context.Background(), `SELECT current_setting($1)`, w.name).Scan(&v); err != nil {
		v = "unreadable: " + err.Error()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.values = append(w.values, v)
	w.pids = append(w.pids, conn.PgConn().PID())
}
