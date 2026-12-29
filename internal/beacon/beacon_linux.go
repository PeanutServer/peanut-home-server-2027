//go:build linux

package beacon

import (
	"net"
	"syscall"
)

// setBroadcast lets the socket reach 255.255.255.255 (Linux is
// conservative about broadcast by default).
func setBroadcast(conn net.PacketConn) {
	f, ok := conn.(*net.UDPConn)
	if !ok {
		return
	}
	rc, err := f.SyscallConn()
	if err != nil {
		return
	}
	_ = rc.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1)
	})
}
