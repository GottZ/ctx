package testrefused

import (
	"context"
	"net"
	"os"
	"syscall"
)

// soReusePort is SO_REUSEPORT, which package syscall does not name: sockets
// that all carry it may be bound to one port, and a socket without it is
// refused the port as long as one of them is.
const soReusePort = 0xf

// reserve binds a port with SO_REUSEPORT and never listens on it, so that
// listenReserved can listen beside it.
func reserve() (addr string, release func(), err error) { return bindLoopback(true) }

func listenReserved(addr string) (net.Listener, error) {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) { serr = setReusePort(int(fd)) }); err != nil { //nolint:gosec // G115: a file descriptor
			return err
		}
		return serr
	}}
	return lc.Listen(context.Background(), "tcp", addr)
}

func setReusePort(fd int) error {
	return os.NewSyscallError("setsockopt", syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, soReusePort, 1))
}
