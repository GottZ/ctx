package testrefused

import (
	"net"
	"testing"
)

// Port is a port of 127.0.0.1 that stays the test's own while servers on it
// come and go: before the first Listen, after a listener closed and between
// two of them a connection to it is refused, and no other socket of the host
// is given it. A server that is closed and started again on the address it
// had before would find the port in the hands of whoever asked for one in
// between.
type Port struct{ addr string }

// Reserve takes a free port to the end of the test.
func Reserve(t testing.TB) *Port {
	t.Helper()
	addr, release, err := reserve()
	if err != nil {
		t.Fatalf("testrefused: %v", err)
	}
	t.Cleanup(release)
	return &Port{addr: addr}
}

// Addr is the port's address.
func (p *Port) Addr() string { return p.addr }

// Listen listens on the port. One listener at a time: a second one would
// share its connections.
func (p *Port) Listen(t testing.TB) net.Listener {
	t.Helper()
	l, err := listenReserved(p.addr)
	if err != nil {
		t.Fatalf("testrefused: %v", err)
	}
	return l
}
