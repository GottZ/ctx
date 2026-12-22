//go:build !unix

package testrefused

import "net"

// hold is a port that was free a moment ago: outside unix nothing keeps the
// next listener from being given it.
func hold() (addr string, release func(), err error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	addr = l.Addr().String()
	return addr, func() {}, l.Close()
}
