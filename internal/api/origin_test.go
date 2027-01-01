package api

import (
	"net/http/httptest"
	"strings"
	"testing"

	"copytrade/internal/config"
	"copytrade/internal/store"
)

// Another website open in the same browser can't write; the dashboard proxy and curl can.
func TestCrossOriginWrites(t *testing.T) {
	h := New(store.NewMemory(), nil, nil, config.Config{}).Handler()
	for _, c := range []struct {
		name, method, path, origin, site string
		want                             int
	}{
		// An empty body gets a 400 from the handler itself: it got through.
		{"proxy, no browser headers", "POST", "/api/executor/kill", "", "", 400},
		{"same origin", "POST", "/api/executor/kill", "http://localhost:8080", "same-origin", 400},
		{"same origin, plain http", "POST", "/api/executor/kill", "http://localhost:8080", "", 400},
		{"other site", "POST", "/api/executor/kill", "https://evil.example", "cross-site", 403},
		{"other site, old browser", "POST", "/api/executor/kill", "https://evil.example", "", 403},
		{"other local port", "POST", "/api/executor/kill", "http://localhost:9999", "same-site", 403},
		{"sandboxed page", "POST", "/api/wallets", "null", "", 403},
		{"other site sell", "POST", "/api/executor/positions/x/sell", "https://evil.example", "cross-site", 403},
		{"other site delete", "DELETE", "/api/wallets/x", "https://evil.example", "cross-site", 403},
		{"reads", "GET", "/api/rotations", "https://evil.example", "cross-site", 200},
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader(""))
		r.Host = "localhost:8080"
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.site != "" {
			r.Header.Set("Sec-Fetch-Site", c.site)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%s: got %d, want %d", c.name, w.Code, c.want)
		}
		if v := w.Header().Get("Access-Control-Allow-Origin"); v != "" {
			t.Errorf("%s: other sites can read the answer (%q)", c.name, v)
		}
	}
}
