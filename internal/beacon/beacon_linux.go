//go:build linux

package beacon

import (
	"net"
	"syscall"
)

// SetBroadcast lets the socket reach (and receive from) 255.255.255.255.
// Linux is conservative about broadcast by default; a nut's `peanut watch`
// nudge listener needs this to hear the Shell's broadcast frames.
func SetBroadcast(conn net.PacketConn) {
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
