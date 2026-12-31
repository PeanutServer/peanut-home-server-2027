package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRedirectHandler(t *testing.T) {
	cases := []struct {
		host, uri, want string
	}{
		{"192.168.1.50", "/", "https://192.168.1.50:9465"},
		{"192.168.1.50:80", "/", "https://192.168.1.50:9465"},
		{"peanut.local", "/api/status", "https://peanut.local:9465/api/status"},
	}
	for _, c := range cases {
		req := httptest.NewRequest("GET", c.uri, nil)
		req.Host = c.host
		w := httptest.NewRecorder()
		RedirectHandler(9465).ServeHTTP(w, req)
		if w.Code != http.StatusMovedPermanently {
			t.Errorf("host %q: want 301, got %d", c.host, w.Code)
		}
		if got := w.Header().Get("Location"); got != c.want {
			t.Errorf("host %q: Location = %q, want %q", c.host, got, c.want)
		}
	}
}
