// Package beacon is the Shell's LAN presence beacon: a small UDP
// broadcast on a well-known port every few seconds. A client install
// listens for it for a moment before falling back to the subnet scan, so
// joining a Shell is instant on a quiet LAN and still works when the
// beacon is off (firewalled Shell, old daemon).
package beacon

import (
	"encoding/json"
	"fmt"
	"net"
	"time"
)

const (
	// Port is the well-known Peanut presence beacon port.
	Port = 9466
	// Interval between broadcasts.
	Interval = 5 * time.Second
)

// Ad is one beacon frame (ver 1).
type Ad struct {
	Shell string `json:"shell"` // the Shell's display name
	Port  int    `json:"port"`  // the Shell's HTTPS API port
	Ver   int    `json:"ver"`
}

// BroadcastAddrs are the frame's default destinations.
func BroadcastAddrs() []string {
	return []string{"255.255.255.255", "224.0.0.1"}
}

// Send broadcasts one frame to every addr.
func Send(ad Ad, addrs []string) error {
	if ad.Ver == 0 {
		ad.Ver = 1
	}
	payload, err := json.Marshal(ad)
	if err != nil {
		return err
	}
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return err
	}
	defer conn.Close()
	setBroadcast(conn)
	for _, a := range addrs {
		dst, err := net.ResolveUDPAddr("udp4", a)
		if err != nil {
			return err
		}
		if _, err := conn.WriteToUDP(payload, dst); err != nil {
			return err
		}
	}
	return nil
}

// Start sends one frame immediately, then every Interval until stop is
// closed.
func Start(ad Ad, stop <-chan struct{}) error {
	if err := Send(ad, BroadcastAddrs()); err != nil {
		return err
	}
	go func() {
		t := time.NewTicker(Interval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				_ = Send(ad, BroadcastAddrs())
			case <-stop:
				return
			}
		}
	}()
	return nil
}

// Discover listens for beacon frames for up to timeout and returns the
// first valid one plus the sender's IP (the Shell's LAN address).
func Discover(timeout time.Duration) (Ad, net.IP, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: Port})
	if err != nil {
		return Ad{}, nil, fmt.Errorf("beacon port busy (%w); subnet scan instead", err)
	}
	defer conn.Close()
	buf := make([]byte, 1024)
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		_ = conn.SetReadDeadline(time.Now().Add(remaining))
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			break // timeout (or a fatal socket error)
		}
		var ad Ad
		if json.Unmarshal(buf[:n], &ad) != nil || ad.Ver != 1 || ad.Shell == "" {
			continue
		}
		return ad, from.IP, nil
	}
	return Ad{}, nil, fmt.Errorf("no Peanut Shell beacon heard")
}
