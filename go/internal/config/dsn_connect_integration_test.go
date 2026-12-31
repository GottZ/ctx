//go:build integration

package config_test

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestDSNConnectsThroughEveryHostSpelling (issue #519, review of PR #553):
// the DSN of each host spelling that names the loopback reaches the test
// database — the bracketed IPv6 spelling, the only one an IPv6 host connected
// with before #519, included. The loopback addresses are the test's own
// (loopbackToDB), so the rows are judged wherever the test runs, also where
// the database does not answer on the loopback of the test process. Skipped
// are only the two rows that name nothing but [::1], on a host that has none.
func TestDSNConnectsThroughEveryHostSpelling(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	cc := pool.Config().ConnConfig
	t.Setenv("PGCONNECT_TIMEOUT", "")
	for _, tc := range []struct{ host, on string }{ // on: the one address that leads to the database
		{"localhost", "127.0.0.1"},
		{"127.0.0.1", "127.0.0.1"},
		{"[::1]", "::1"},
		{"::1", "::1"},
		// A list, read host by host: [::1] hangs up, so localhost has to
		// connect as the first entry and as the second.
		{"localhost,[::1]", "127.0.0.1"},
		{"[::1],localhost", "127.0.0.1"},
	} {
		t.Run(tc.host, func(t *testing.T) {
			port := loopbackToDB(t, tc.on, net.JoinHostPort(cc.Host, strconv.Itoa(int(cc.Port))))
			cfg := &config.Config{Server: config.ServerConfig{DBUser: cc.User, DBPass: cc.Password, DBHost: tc.host, DBPort: port, DB: cc.Database, DBSSL: "disable"}}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			conn, err := pgx.Connect(ctx, cfg.DSN())
			if err != nil {
				t.Fatalf("CONTEXT_DB_HOST %q: %v", tc.host, err)
			}
			defer func() { _ = conn.Close(context.Background()) }()
			var db string
			if err := conn.QueryRow(ctx, `SELECT current_database()`).Scan(&db); err != nil || db != cc.Database {
				t.Errorf("CONTEXT_DB_HOST %q: connected to %q (%v), want %q", tc.host, db, err, cc.Database)
			}
		})
	}
}

// loopbackToDB opens 127.0.0.1 and [::1] at one port and returns the port.
// The address on leads to the database at db; the other one hangs up on every
// connection, so a DSN connects through on or not at all. It is opened all the
// same: at a port that is free on one address only, somebody else could answer
// on the other. A host without an IPv6 loopback cannot open [::1]: a row that
// needs it is skipped, and for the others nobody is there. Everything opened
// here is closed, and every goroutine has ended, when the test ends.
func loopbackToDB(t *testing.T, on, db string) int {
	t.Helper()
	var running sync.WaitGroup
	t.Cleanup(running.Wait) // cleanups run last to first: the listeners are closed by then
	listen := func(host string, port int) (net.Listener, int, error) {
		ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return nil, 0, err
		}
		t.Cleanup(func() { _ = ln.Close() })
		return ln, ln.Addr().(*net.TCPAddr).Port, nil
	}
	serve := func(ln net.Listener, leads bool) {
		running.Go(func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return // closed: the test is over
				}
				if !leads {
					_ = c.Close()
					continue
				}
				running.Go(func() { relay(t, c, db) })
			}
		})
	}
	for {
		v6, port, noV6 := listen("::1", 0)
		if noV6 != nil && on == "::1" {
			t.Skipf("no IPv6 loopback on this host, [::1] cannot be opened: %v", noV6)
		}
		v4, port, err := listen("127.0.0.1", port) // port 0, any, without an IPv6 loopback
		if noV6 == nil && errors.Is(err, syscall.EADDRINUSE) {
			continue // taken on 127.0.0.1; [::1] keeps it, so the next round gets another
		}
		if err != nil {
			t.Fatalf("open 127.0.0.1: %v", err)
		}
		serve(v4, on == "127.0.0.1")
		if noV6 == nil {
			serve(v6, on == "::1")
		}
		return port
	}
}

// relay carries one connection to the database and back until one side closes
// it or the test ends.
func relay(t *testing.T, c net.Conn, db string) {
	defer func() { _ = c.Close() }()
	ctx, done := context.WithCancel(t.Context())
	defer done()
	up, err := new(net.Dialer).DialContext(ctx, "tcp", db)
	if err != nil {
		t.Errorf("no way from the loopback to the test database: %v", err)
		return
	}
	defer func() { _ = up.Close() }()
	var ways sync.WaitGroup
	for _, way := range []struct{ to, from net.Conn }{{up, c}, {c, up}} {
		ways.Go(func() {
			defer done()
			_, _ = io.Copy(way.to, way.from)
		})
	}
	<-ctx.Done()
	_, _ = c.Close(), up.Close() // ends the copy that still reads
	ways.Wait()
}
