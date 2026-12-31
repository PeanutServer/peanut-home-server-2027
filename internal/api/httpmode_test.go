package api

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/peanut-hs/peanut/internal/config"
	"github.com/peanut-hs/peanut/internal/store"
)

// TestStatusCarriesTLSFlag: /api/status tells clients which scheme the
// Shell speaks (v0.5.0: HTTP by default; tls = true re-enables HTTPS).
func TestStatusCarriesTLSFlag(t *testing.T) {
	s, cfg, _ := newTestServer(t, t.TempDir())
	code, body := do(t, s, "GET", "/api/status", "", "")
	if code != 200 {
		t.Fatalf("status: %d", code)
	}
	if !strings.Contains(body, `"tls":false`) {
		t.Fatalf("default (HTTP) status lacks tls:false: %s", body)
	}
	cfg.TLS = boolPtr(true)
	code, body = do(t, s, "GET", "/api/status", "", "")
	if code != 200 || !strings.Contains(body, `"tls":true`) {
		t.Fatalf("tls:true status: %d %s", code, body)
	}
}

// TestSetupGETCarriesTLSFlag: the web UI reads the same flag from
// /api/setup to hide the (dormant) browser-pairing UI on HTTP Shells.
func TestSetupGETCarriesTLSFlag(t *testing.T) {
	s, cfg, _ := newTestServer(t, t.TempDir())
	code, body := do(t, s, "GET", "/api/setup", "", "")
	if code != 200 || !strings.Contains(body, `"tls":false`) {
		t.Fatalf("setup GET: %d %s", code, body)
	}
	cfg.TLS = boolPtr(true)
	code, body = do(t, s, "GET", "/api/setup", "", "")
	if code != 200 || !strings.Contains(body, `"tls":true`) {
		t.Fatalf("setup GET tls: %d %s", code, body)
	}
}

// TestServeHTTPModeDualListener: HTTP mode serves the dashboard on the
// canonical port AND on redirect_addr (the friendly :80 entry point).
func TestServeHTTPModeDualListener(t *testing.T) {
	cfg := config.Default()
	if cfg.TLS == nil || *cfg.TLS {
		t.Fatalf("default TLS = %v, want false", cfg.TLS)
	}
	cfg.Listen = "127.0.0.1:29465"
	cfg.RedirectAddr = "127.0.0.1:29466"
	st, err := store.OpenWith(t.TempDir(), t.TempDir(), "")
	if err != nil {
		t.Fatalf("OpenWith: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	s := New(st, cfg, t.TempDir()+"/peanut.toml", t.TempDir()+"/poolctl")
	serveErrCh := make(chan error, 1)
	go func() { serveErrCh <- s.Serve() }()
	for _, addr := range []string{"127.0.0.1:29465", "127.0.0.1:29466"} {
		// Raw probe: what do the raw bytes on the wire say?
		if conn, rerr := net.DialTimeout("tcp", addr, 2*time.Second); rerr == nil {
			conn.Write([]byte("GET /api/health HTTP/1.1\r\nHost: " + addr + "\r\nConnection: close\r\n\r\n"))
			raw, _ := io.ReadAll(io.LimitReader(conn, 128))
			conn.Close()
			t.Logf("RAW %s -> %q", addr, raw[:min(len(raw), 60)])
		} else {
			t.Logf("RAW %s -> dial: %v", addr, rerr)
		}
		deadline := time.Now().Add(5 * time.Second)
		var ok bool
		var lastErr error
		for time.Now().Before(deadline) {
			resp, err := http.Get("http://" + addr + "/api/health")
			if err == nil {
				lastErr = nil
				code := resp.StatusCode
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
				resp.Body.Close()
				if code != 200 {
					lastErr = fmt.Errorf("status %d body=%s", code, b)
				}
				if code == 200 {
					ok = true
					break
				}
				lastErr = fmt.Errorf("status %d", code)
			} else {
				lastErr = err
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !ok {
			select {
			case serr := <-serveErrCh:
				t.Fatalf("http://%s never served /api/health: %v (serve error: %v)", addr, lastErr, serr)
			default:
				t.Fatalf("http://%s never served /api/health: %v", addr, lastErr)
			}
		}
	}
}
