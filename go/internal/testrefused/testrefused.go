// Package testrefused gives a test a loopback address that refuses every
// connection for as long as the test runs.
//
// The usual way to such an address, a server that is started and closed
// again, gives its port back to the kernel, and the next listener of the
// test, or of another test process on the host, may be given the same one.
// The request the test expects to be refused is then answered by that
// listener: a walk over the rows "refused, 503, 500" met the 500 first
// (issue #632). A port that is bound and never listened on stays taken: no
// listener is given it, and connecting to it is refused.
//
// Test helper only: no production code imports it.
package testrefused

import "testing"

// Addr is a 127.0.0.1 address with a port that is taken to the end of the
// test and that nobody listens on.
func Addr(t testing.TB) string {
	t.Helper()
	addr, release, err := hold()
	if err != nil {
		t.Fatalf("testrefused: %v", err)
	}
	t.Cleanup(release)
	return addr
}

// URL is the http URL of Addr.
func URL(t testing.TB) string {
	t.Helper()
	return "http://" + Addr(t)
}
