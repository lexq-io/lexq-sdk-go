//go:build unix

package lexq

import (
	"net"
	"syscall"
)

// arrived reports whether anything came over the connection that nobody has read yet: bytes, or
// the end of the connection.
func arrived(conn net.Conn) bool {
	socket, ok := conn.(syscall.Conn)
	if !ok {
		return false
	}
	raw, err := socket.SyscallConn()
	if err != nil {
		return true
	}
	var seen error
	err = raw.Read(func(fd uintptr) bool {
		_, _, seen = syscall.Recvfrom(int(fd), make([]byte, 1), syscall.MSG_PEEK)
		return true
	})
	return err != nil || seen != syscall.EAGAIN
}
