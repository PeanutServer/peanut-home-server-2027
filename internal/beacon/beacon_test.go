package beacon

import (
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
	Start(func() string { return name.Load().(string) }, 12345, 300*time.Millisecond, stop)

	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			ad, ip, err := Discover(800 * time.Millisecond)
			if err == nil && ad.Shell == want {
				if ad.Port != 12345 || ad.Ver != 1 || ip.String() != "127.0.0.1" {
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
