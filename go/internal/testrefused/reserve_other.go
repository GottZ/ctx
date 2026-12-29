//go:build !linux

package testrefused

import (
	"errors"
	"net"
)

// reserve is a port that was free a moment ago: elsewhere nothing keeps it
// between two listeners.
func reserve() (addr string, release func(), err error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	addr = l.Addr().String()
	return addr, func() {}, l.Close()
}

func listenReserved(addr string) (net.Listener, error) { return net.Listen("tcp", addr) }

func setReusePort(int) error { return errors.ErrUnsupported }
