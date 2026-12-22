package handler

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/testrefused"
)

// pipeNet is an in-process network for a synctest bubble (issue #756): each
// host is an http.Server on a listener of net.Pipe connections, and an
// address nothing serves refuses the connection. The probes reach it through
// http.DefaultClient, whose transport it replaces until the bubble ends (the
// handler package runs no parallel tests). A loopback connection would keep
// the bubble from ever waiting durably, so its clock could not move.
type pipeNet struct {
	t     *testing.T
	mu    sync.Mutex
	hosts map[string]*pipeListener
	next  int
}

// newPipeNet routes http.DefaultClient into a new pipeNet for the rest of the
// bubble of t.
func newPipeNet(t *testing.T) *pipeNet {
	t.Helper()
	n := &pipeNet{t: t, hosts: make(map[string]*pipeListener)}
	tr := &http.Transport{DialContext: n.dial}
	prev := http.DefaultClient.Transport
	http.DefaultClient.Transport = tr
	t.Cleanup(func() {
		http.DefaultClient.Transport = prev
		tr.CloseIdleConnections()
	})
	return n
}

// address returns a base URL of its own on the network and its host:port.
func (n *pipeNet) address() (string, string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.next++
	addr := fmt.Sprintf("127.0.0.1:%d", 20000+n.next)
	return "http://" + addr, addr
}

// serve serves h at a new address and returns its base URL.
func (n *pipeNet) serve(h http.HandlerFunc) string {
	url, addr := n.address()
	l := &pipeListener{addr: addr, conns: make(chan net.Conn), done: make(chan struct{})}
	n.mu.Lock()
	n.hosts[addr] = l
	n.mu.Unlock()
	srv := &http.Server{Handler: h, ReadHeaderTimeout: time.Minute}
	go func() { _ = srv.Serve(l) }()
	n.t.Cleanup(func() { _ = srv.Close() })
	return url
}

// slow serves GET / after d (or as soon as the prober gives up), counting
// its requests in hits when hits is non-nil — slowBackend on this network.
func (n *pipeNet) slow(d time.Duration, hits *atomic.Int32) string {
	return n.serve(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		select {
		case <-time.After(d):
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusOK)
	})
}

// status serves GET / with status at once.
func (n *pipeNet) status(status int) string {
	return n.serve(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
}

// refusing returns a base URL nothing serves: connecting to it is refused.
func (n *pipeNet) refusing() string {
	url, _ := n.address()
	return url
}

func (n *pipeNet) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	n.mu.Lock()
	l := n.hosts[addr]
	n.mu.Unlock()
	refused := &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
	if l == nil {
		return nil, refused
	}
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.done:
	case <-ctx.Done():
		refused.Err = ctx.Err()
	}
	_ = client.Close()
	_ = server.Close()
	return nil, refused
}

// pipeListener hands the server ends of pipeNet's connections to its server.
type pipeListener struct {
	addr  string
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr(l.addr) }

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

// refusingPool is brokenPool without the network, for a synctest bubble:
// every connection attempt is refused at once by its dialer, where a dial to
// a closed loopback port is I/O the bubble's clock does not wait for.
func refusingPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pc, err := pgxpool.ParseConfig("postgres://test:test@127.0.0.1:1/test?sslmode=disable")
	if err != nil {
		t.Fatalf("pgxpool.ParseConfig: %v", err)
	}
	pc.ConnConfig.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	pc.ConnConfig.DialFunc = func(_ context.Context, network, _ string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), pc)
	if err != nil {
		t.Fatalf("pgxpool.NewWithConfig: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// TestHealthSlowFirstCandidateKeepsTheWholeBudget (issue #519, the review of
// #530 point 1) — the shares of a role's candidates cut a first candidate
// that answers slower than its share, and when every later one fails the
// role was reported down although its first candidate works (before #530 it
// had the whole budget and served). The first candidate now runs on while
// the later ones are tried, a share a later one leaves by failing fast goes
// back to it, and its answer counts within the round's whole budget. The
// table of the review, at a budget of 400 ms (the review's 4 s scaled):
// the first answers after 150, 250 or 390 ms; the others refuse the
// connection, answer 503 or hang.
//
// Each case runs in a synctest bubble over a pipeNet and a refusingPool
// (issue #756): the round's budget, the shares and the backends' delays run
// on the bubble's clock, which moves only while every goroutine of the round
// waits, so the first candidate's answer at 390 ms comes 10 ms before the
// round ends on any host. On the wall clock those 10 ms were the whole
// margin, and a loaded two-core runner spent them between the start of the
// round and the backend's answer.
func TestHealthSlowFirstCandidateKeepsTheWholeBudget(t *testing.T) {
	const budget = 400 * time.Millisecond
	setHealthBudget(t, budget)
	freshHealthNotice(t)
	others := map[string]func(n *pipeNet) string{
		"refused": (*pipeNet).refusing,
		"503":     func(n *pipeNet) string { return n.status(http.StatusServiceUnavailable) },
		"hanging": func(n *pipeNet) string { return n.slow(time.Hour, nil) },
	}
	for _, n := range []int{2, 3} {
		for _, after := range []time.Duration{150 * time.Millisecond, 250 * time.Millisecond, 390 * time.Millisecond} {
			for kind, other := range others {
				t.Run(fmt.Sprintf("%d candidates, first after %v, others %s", n, after, kind), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						var firstHits atomic.Int32
						pn := newPipeNet(t)
						id := fmt.Sprintf("i519-slowfirst-%d-%d-%s", n, after.Milliseconds(), kind)
						snap := []backends.Backend{
							operatorRow(id+"-e", pn.slow(0, nil), backends.RoleEmbed, backends.RoleDream),
							operatorRow(id+"-1", pn.slow(after, &firstHits), backends.RoleSynthesis),
						}
						for i := 2; i <= n; i++ {
							snap = append(snap, operatorRow(fmt.Sprintf("%s-%d", id, i), other(pn), backends.RoleSynthesis))
						}
						h := roundHandler(refusingPool(t), seededBackends(snap...))
						logs := installRejectLogCapture(t)
						got := askHealth(h, 0)
						waitHealthRounds(t)
						if got["chat"] != "ok" {
							t.Errorf("services %v, want chat=ok — the first candidate answers within the budget", got)
						}
						if hits := firstHits.Load(); hits != 1 {
							t.Errorf("the first candidate saw %d requests, want 1", hits)
						}
						wantLines(t, logs, backends.RoleSynthesis, snap[1].Name, 0, 0)
					})
				})
			}
		}
	}
}

// TestHealthCandidateAfterAFastFailureGetsTheRest — the other side of the
// shares: a first candidate that fails at once hands the rest of the budget
// to the next one at once, which answers after 300 ms of a 400 ms budget and
// serves the role (a next candidate that waited for the first one's share
// would have 200 ms left).
func TestHealthCandidateAfterAFastFailureGetsTheRest(t *testing.T) {
	setHealthBudget(t, 400*time.Millisecond)
	freshHealthNotice(t)
	up := slowBackend(t, 0, nil)
	next := operatorRow("i519-fastfail-2", slowBackend(t, 300*time.Millisecond, nil), backends.RoleSynthesis)
	h := roundHandler(brokenPool(t), seededBackends(operatorRow("i519-fastfail-e", up, backends.RoleEmbed, backends.RoleDream),
		operatorRow("i519-fastfail-1", testrefused.URL(t), backends.RoleSynthesis), next))
	logs := installRejectLogCapture(t)
	got := askHealth(h, 0)
	waitHealthRounds(t)
	if got["chat"] != "ok" {
		t.Errorf("services %v, want chat=ok — the second candidate answers within what the first left", got)
	}
	wantLines(t, logs, backends.RoleSynthesis, next.Name, 0, 0)
}
