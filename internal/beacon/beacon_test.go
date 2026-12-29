package beacon

import (
	"strconv"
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
