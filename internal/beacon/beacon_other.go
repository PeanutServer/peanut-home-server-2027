//go:build !linux

package beacon

import "net"

// SetBroadcast is a no-op off Linux (clients there only listen).
func SetBroadcast(conn net.PacketConn) {}
