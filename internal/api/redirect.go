package api

import (
	"net"
	"net/http"
	"strconv"
)

// RedirectHandler serves the plain-HTTP companion listener: its only job
// is to bounce http://traffic to the TLS dashboard, so typing the
// server's address (or http://<ip>) lands the admin on the web setup
// instead of a connection-refused page. The TLS dashboard itself does
// the real work on :9465.
func RedirectHandler(port int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil && h != "" {
			host = h
		}
		target := "https://" + host + ":" + strconv.Itoa(port)
		if r.RequestURI != "" && r.RequestURI != "/" {
			target += r.RequestURI
		}
		http.Redirect(w, r, target, http.StatusMovedPermanently)
	})
}
