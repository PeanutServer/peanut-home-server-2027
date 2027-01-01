package beacon

import (
	"encoding/json"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

type discoverResult struct {
	ad  Ad
	ip  string
	err error
}

func TestSendDiscoverLoopback(t *testing.T) {
	done := make(chan discoverResult, 1)
	go func() {
		ad, ip, err := Discover(3 * time.Second)
		var ipStr string
		if ip != nil {
			ipStr = ip.String()
		}
		done <- discoverResult{ad, ipStr, err}
	}()
	time.Sleep(150 * time.Millisecond) // let the listener settle
	if err := Send(Ad{Shell: "TestShell", Port: 9465}, []string{"127.0.0.1:" + strconv.Itoa(Port)}); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.ad.Shell != "TestShell" || r.ad.Port != 9465 || r.ad.Ver != 1 {
			t.Fatalf("bad ad: %+v", r.ad)
		}
		if r.ip != "127.0.0.1" {
			t.Fatalf("sender ip = %s", r.ip)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("discover timed out")
	}
}

func TestDiscoverTimeout(t *testing.T) {
	_, _, err := Discover(300 * time.Millisecond)
	if err == nil {
		t.Fatal("expected a timeout error")
	}
}

func TestIntervalIsTenSeconds(t *testing.T) {
	if Interval != 10*time.Second {
		t.Fatalf("Interval = %v, want 10s", Interval)
	}
}

// TestStartDynamicName covers the reliability contract: the beacon
// runs on one socket, and the Shell's display name (which the setup
// wizard can change) is read live on every frame.
func TestStartDynamicName(t *testing.T) {
	var name atomic.Value
	name.Store("First Shell")
	stop := make(chan struct{})
	defer close(stop)
	Start(func() string { return name.Load().(string) }, func() int { return 2 }, 12345, 300*time.Millisecond, stop)

	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			ad, ip, err := Discover(800 * time.Millisecond)
			if err == nil && ad.Shell == want {
				if ad.Port != 12345 || ad.Ver != 1 || ad.Num != 2 || ip.String() != "127.0.0.1" {
					t.Fatalf("bad ad: %+v ip=%s", ad, ip)
				}
				return
			}
		}
		t.Fatalf("never heard a frame advertising %q", want)
	}

	waitFor("First Shell")
	name.Store("Second Shell")
	waitFor("Second Shell")
}

// TestBackupFrameFields checks a nudge frame carries the right fields and
// marshals them (an old client that only reads shell/port still works).
func TestBackupFrameFields(t *testing.T) {
	ad := BackupFrame("TestShell", 3, "kitchen-pc", "cafe0001deadbeef", 9465)
	if ad.Kind != KindBackup {
		t.Fatalf("Kind = %q, want %q", ad.Kind, KindBackup)
	}
	if ad.Nut != "kitchen-pc" {
		t.Fatalf("Nut = %q", ad.Nut)
	}
	if ad.Nonce != "cafe0001deadbeef" {
		t.Fatalf("Nonce = %q", ad.Nonce)
	}
	if ad.Shell != "TestShell" || ad.Num != 3 || ad.Port != 9465 || ad.Ver != 1 {
		t.Fatalf("bad frame: %+v", ad)
	}
	b, err := json.Marshal(ad)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["kind"] != "backup" || m["nut"] != "kitchen-pc" || m["shell"] != "TestShell" || m["port"] != float64(9465) {
		t.Fatalf("marshalled frame missing fields: %s", b)
	}
}

// TestDiscoverSkipsBackupNudge covers the nudge/presence separation: a
// fallback nudge frame is NOT a presence ad, so Discover skips it and
// keeps listening until a real presence ad arrives.
func TestDiscoverSkipsBackupNudge(t *testing.T) {
	done := make(chan discoverResult, 1)
	go func() {
		ad, ip, err := Discover(4 * time.Second)
		var ipStr string
		if ip != nil {
			ipStr = ip.String()
		}
		done <- discoverResult{ad, ipStr, err}
	}()
	time.Sleep(150 * time.Millisecond) // let the listener settle
	// A nudge for another nut must be skipped, not "the Shell is here".
	if err := Send(BackupFrame("TestShell", 1, "other-nut", "deadbeefcafe0001", 9465), []string{"127.0.0.1:" + strconv.Itoa(Port)}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond) // let Discover read + skip the nudge
	// A real presence ad, then Discover must return IT (not the nudge).
	if err := Send(Ad{Shell: "TestShell", Port: 9465}, []string{"127.0.0.1:" + strconv.Itoa(Port)}); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.ad.Shell != "TestShell" || r.ad.Port != 9465 || r.ad.Kind != KindPresence {
			t.Fatalf("expected the presence ad, got %+v", r.ad)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("discover timed out")
	}
}
