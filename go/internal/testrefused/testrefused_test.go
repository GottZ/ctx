//go:build unix

package testrefused

import (
	"errors"
	"net"
	"runtime"
	"syscall"
	"testing"
)

// TestAddrRefusesWhileTheTestRuns: a connection to the address is refused,
// and its port is given to nobody else: a listener that asks for it is
// turned away.
func TestAddrRefusesWhileTheTestRuns(t *testing.T) {
	addr := Addr(t)
	if c, err := net.Dial("tcp", addr); !errors.Is(err, syscall.ECONNREFUSED) {
		if err == nil {
			_ = c.Close()
		}
		t.Errorf("dial %s: %v, want the connection refused", addr, err)
	}
	if l, err := net.Listen("tcp", addr); !errors.Is(err, syscall.EADDRINUSE) {
		if err == nil {
			_ = l.Close()
		}
		t.Errorf("listen on %s: %v, want the address in use", addr, err)
	}
}

// TestAddrIsFreeAfterTheTest: the port goes back when the test that asked
// for it ends. Any other process may be given it at that moment, so one port
// of a few that can be listened on again is enough.
func TestAddrIsFreeAfterTheTest(t *testing.T) {
	var errs []error
	for range 20 {
		var addr string
		t.Run("holds it", func(t *testing.T) { addr = Addr(t) })
		l, err := net.Listen("tcp", addr)
		if err == nil {
			_ = l.Close()
			return
		}
		errs = append(errs, err)
	}
	t.Errorf("no port could be listened on after the test that held it: %v", errors.Join(errs...))
}

// TestReservedPortStaysBetweenListeners: a port of Reserve serves while a
// listener is on it, and before, between and after listeners it refuses
// connections and nobody else is given it.
func TestReservedPortStaysBetweenListeners(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reserve_other.go: nothing holds the port between two listeners")
	}
	p := Reserve(t)
	free := func(when string) {
		t.Helper()
		if c, err := net.Dial("tcp", p.Addr()); !errors.Is(err, syscall.ECONNREFUSED) {
			if err == nil {
				_ = c.Close()
			}
			t.Errorf("%s: dial %s: %v, want the connection refused", when, p.Addr(), err)
		}
		if l, err := net.Listen("tcp", p.Addr()); !errors.Is(err, syscall.EADDRINUSE) {
			if err == nil {
				_ = l.Close()
			}
			t.Errorf("%s: another listener on %s: %v, want the address in use", when, p.Addr(), err)
		}
	}
	free("before the first listener")
	for range 2 {
		l := p.Listen(t)
		c, err := net.Dial("tcp", p.Addr())
		if err != nil {
			t.Fatalf("dial the listener: %v", err)
		}
		_ = c.Close()
		_ = l.Close()
		free("after the listener closed")
	}
}
