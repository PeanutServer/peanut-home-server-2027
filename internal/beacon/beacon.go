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
	"strconv"
	"time"
)

const (
	// Port is the well-known Peanut presence beacon port.
	Port = 9466
	// Interval between broadcasts.
	Interval = 10 * time.Second
)

// Ad is one beacon frame (ver 1).
//
// Kind is empty (or "presence") for a presence ad. Kind "backup" is the
// Shell's fallback nudge (DESIGN D7): a frame addressed to one nut telling
// it its scheduled backup window has passed without a new backup. Old
// clients ignore the extra fields (omitempty); their Discover still reads
// Shell/Port from a nudge frame harmlessly.
type Ad struct {
	Shell string `json:"shell"` // the Shell's display name
	Port  int    `json:"port"`  // the Shell's HTTPS API port
	Ver   int    `json:"ver"`
	// Num is the Shell's number on its LAN (a business running more
	// than one Shell numbers them 1, 2, ...). 0 = the Shell does not
	// number its Shells; old clients ignore the field.
	Num   int    `json:"num,omitempty"`
	Kind  string `json:"kind,omitempty"`  // "" / "presence" | "backup"
	Nut   string `json:"nut,omitempty"`   // target nut name (kind "backup")
	Nonce string `json:"nonce,omitempty"` // unique per nudge (idempotency)
}

const (
	KindPresence = ""       // a plain presence ad
	KindBackup   = "backup" // a fallback nudge to a scheduled nut
)

// BackupFrame builds a fallback nudge frame for the named nut. num is
// the Shell's LAN number (0 = unnumbered); it rides along so a client
// always knows which Shell is speaking to it.
func BackupFrame(shell string, num int, nut, nonce string, apiPort int) Ad {
	return Ad{Shell: shell, Num: num, Port: apiPort, Ver: 1, Kind: KindBackup, Nut: nut, Nonce: nonce}
}

// BroadcastAddrs are the frame's default destinations (host:port).
// 127.0.0.1 is deliberate: a home LAN that swallows its own
// broadcasts (containers, some APs) still lets a client on the same
// host find the Shell, and the extra frame costs ~100 bytes a tick.
func BroadcastAddrs() []string {
	raw := []string{"127.0.0.1", "255.255.255.255", "224.0.0.1"}
	out := make([]string, len(raw))
	for i, a := range raw {
		out[i] = net.JoinHostPort(a, strconv.Itoa(Port))
	}
	return out
}

// open returns a UDP socket that may reach broadcast destinations.
func open() (*net.UDPConn, error) {
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return nil, err
	}
	SetBroadcast(conn)
	return conn, nil
}

// Send broadcasts one frame to every addr (one short-lived socket;
// used by tests and one-shot probes).
func Send(ad Ad, addrs []string) error {
	if ad.Ver == 0 {
		ad.Ver = 1
	}
	payload, err := json.Marshal(ad)
	if err != nil {
		return err
	}
	conn, err := open()
	if err != nil {
		return err
	}
	defer conn.Close()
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

// Start runs the presence beacon: one frame immediately, then every
// `every` (the daemon passes Interval) until stop is closed. Everything
// happens in one goroutine on
// one persistent socket. name supplies the current Shell display name
// on every send (the setup wizard can rename the Shell while the beacon
// is running), num supplies the Shell's LAN number the same way.
// Failures are transient by nature on a home LAN (an
// interface flaps, a firewall blips) and are absorbed: the beacon
// reopens its socket on a failed write and keeps going, so a hiccup at
// boot never silences the Shell.
func Start(name func() string, num func() int, apiPort int, every time.Duration, stop <-chan struct{}) {
	go func() {
		conn, err := open()
		if err != nil {
			return // no UDP at all; Discover falls back to the subnet scan
		}
		defer conn.Close()
		dsts := make([]*net.UDPAddr, 0, len(BroadcastAddrs()))
		for _, a := range BroadcastAddrs() {
			if dst, err := net.ResolveUDPAddr("udp4", a); err == nil {
				dsts = append(dsts, dst)
			}
		}
		send := func() {
			payload, _ := json.Marshal(Ad{Shell: name(), Num: num(), Port: apiPort, Ver: 1})
			for _, dst := range dsts {
				if _, err := conn.WriteToUDP(payload, dst); err != nil {
					if fresh, err2 := open(); err2 == nil {
						conn.Close()
						conn = fresh
					}
					return
				}
			}
		}
		send()
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				send()
			case <-stop:
				return
			}
		}
	}()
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
		// A nudge frame (kind "backup") is not a presence ad; skip it so a
		// fallback ping never masquerades as "the Shell is here".
		if json.Unmarshal(buf[:n], &ad) != nil || ad.Ver != 1 || ad.Shell == "" || ad.Kind == KindBackup {
			continue
		}
		return ad, from.IP, nil
	}
	return Ad{}, nil, fmt.Errorf("no Peanut Shell beacon heard")
}
