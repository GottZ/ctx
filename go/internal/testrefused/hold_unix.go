//go:build unix

package testrefused

import (
	"fmt"
	"syscall"
)

// hold binds a port of 127.0.0.1 without listening on it; release gives it
// back.
func hold() (addr string, release func(), err error) { return bindLoopback(false) }

// bindLoopback is hold; with share the port may be bound again by sockets
// that say so as well (setReusePort).
func bindLoopback(share bool) (addr string, release func(), err error) {
	syscall.ForkLock.RLock()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return "", nil, fmt.Errorf("socket: %w", err)
	}
	release = func() { _ = syscall.Close(fd) }
	if share {
		if err := setReusePort(fd); err != nil {
			release()
			return "", nil, err
		}
	}
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		release()
		return "", nil, fmt.Errorf("bind: %w", err)
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		release()
		return "", nil, fmt.Errorf("getsockname: %w", err)
	}
	in4, ok := sa.(*syscall.SockaddrInet4)
	if !ok {
		release()
		return "", nil, fmt.Errorf("the socket is bound to a %T", sa)
	}
	return fmt.Sprintf("127.0.0.1:%d", in4.Port), release, nil
}
