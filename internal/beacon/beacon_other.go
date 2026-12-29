//go:build !linux

package beacon

import "net"

// setBroadcast is a no-op off Linux (clients there only listen).
func setBroadcast(conn net.PacketConn) {}
