package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/tabloy/keygate/internal/config"
)

// In production a page on another origin cannot make the API act with
// the visitor's session: a write carrying the session cookie is refused
// unless the browser says it is from this origin, whether or not it
// asked first (a form or a text/plain fetch sends no preflight). The
// dashboard itself, behind a proxy that rewrites Host or with BASE_URL
// written with its default port, and callers without the cookie (API
// keys, apps such as a Tauri webview with its own Origin, curl) go
// through.
func TestCrossSiteWritesWithTheSessionAreRefused(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{Environment: "production", BaseURL: "https://keygate.example.com:443"}
	r := gin.New()
	r.Use(corsMiddleware(cfg))
	ran := false
	handle := func(c *gin.Context) { ran = true; c.Status(http.StatusOK) }
	r.POST("/api/v1/admin/team", handle)
	r.GET("/api/v1/admin/team", handle)
	r.POST("/api/v1/license/verify", handle)

	type hdr map[string]string
	for _, tc := range []struct {
		name, method, path, host string
		cookie                   bool
		h                        hdr
		runs                     bool
	}{
		{"sibling subdomain, text/plain", "POST", "/api/v1/admin/team", "keygate.example.com", true,
			hdr{"Origin": "https://evil.example.com", "Sec-Fetch-Site": "same-site", "Content-Type": "text/plain"}, false},
		{"sibling subdomain, old browser", "POST", "/api/v1/admin/team", "keygate.example.com", true,
			hdr{"Origin": "https://evil.example.com", "Content-Type": "application/x-www-form-urlencoded"}, false},
		{"same host over http", "POST", "/api/v1/admin/team", "keygate.example.com", true,
			hdr{"Origin": "http://keygate.example.com", "Sec-Fetch-Site": "cross-site"}, false},
		{"opaque origin", "POST", "/api/v1/admin/team", "keygate.example.com", true,
			hdr{"Origin": "null", "Sec-Fetch-Site": "cross-site"}, false},
		{"dashboard", "POST", "/api/v1/admin/team", "keygate.example.com", true,
			hdr{"Origin": "https://keygate.example.com", "Sec-Fetch-Site": "same-origin"}, true},
		{"dashboard behind a proxy rewriting Host", "POST", "/api/v1/admin/team", "keygate:9000", true,
			hdr{"Origin": "https://keygate.example.com", "Sec-Fetch-Site": "same-origin"}, true},
		{"dashboard, old browser, proxy, BASE_URL with :443", "POST", "/api/v1/admin/team", "keygate:9000", true,
			hdr{"Origin": "https://keygate.example.com"}, true},
		{"cross-site read", "GET", "/api/v1/admin/team", "keygate.example.com", true,
			hdr{"Origin": "https://evil.example.com", "Sec-Fetch-Site": "cross-site"}, true},
		{"no cookie: Tauri app", "POST", "/api/v1/license/verify", "keygate.example.com", false,
			hdr{"Origin": "tauri://localhost", "Content-Type": "application/json"}, true},
		{"no Origin: curl with a cookie", "POST", "/api/v1/admin/team", "keygate.example.com", true, hdr{}, true},
	} {
		ran = false
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"email":"x@example.com","role":"owner"}`))
		req.Host = tc.host
		for k, v := range tc.h {
			req.Header.Set(k, v)
		}
		if tc.cookie {
			req.AddCookie(&http.Cookie{Name: "session", Value: "s"})
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if ran != tc.runs || (!tc.runs && w.Code != http.StatusForbidden) {
			t.Errorf("%s: status %d, handler ran %v; want ran %v", tc.name, w.Code, ran, tc.runs)
		}
		if !tc.runs && w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%s: refused, but with CORS headers", tc.name)
		}
	}
}

// BASE_URL is trusted as the origin a browser sends for it, however it
// is written: upper case, or a default port on a name or an IPv6 host.
// What is checked is an old browser (no Sec-Fetch-Site) behind a proxy
// that rewrites Host, where only BASE_URL can vouch for the dashboard.
func TestBaseURLIsTrustedAsTheBrowserWritesIt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct{ base, origin string }{
		{"https://Keygate.Example.com", "https://keygate.example.com"},
		{"https://keygate.example.com:443/", "https://keygate.example.com"},
		{"https://[2001:db8::1]:443", "https://[2001:db8::1]"},
		{"http://keygate.example.com:8080", "http://keygate.example.com:8080"},
	} {
		r := gin.New()
		r.Use(corsMiddleware(&config.Config{Environment: "production", BaseURL: tc.base}))
		r.POST("/x", func(c *gin.Context) { c.Status(http.StatusOK) })
		req := httptest.NewRequest("POST", "/x", nil)
		req.Host = "keygate:9000"
		req.Header.Set("Origin", tc.origin)
		req.AddCookie(&http.Cookie{Name: "session", Value: "s"})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Errorf("BASE_URL %q, Origin %q: status %d, want the dashboard let through", tc.base, tc.origin, w.Code)
		}
	}
}

// Staging, and an unset ENVIRONMENT (which defaults to "development"),
// are both publicly reachable in practice, not the trusted loopback dev
// case IsDevLoginAllowed carves out: they must guard the session the
// same way production does, not fall through to the permissive,
// credentialed CORS answer and skip the CSRF check entirely. Only a
// genuine loopback BASE_URL gets that relaxation.
func TestNonLoopbackEnvironmentsAreGuardedLikeProduction(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, env := range []string{"staging", "development", ""} {
		cfg := &config.Config{Environment: env, BaseURL: "https://keygate.example.com"}
		r := gin.New()
		r.Use(corsMiddleware(cfg))
		ran := false
		r.POST("/api/v1/admin/team", func(c *gin.Context) { ran = true; c.Status(http.StatusOK) })

		req := httptest.NewRequest("POST", "/api/v1/admin/team", strings.NewReader(`{}`))
		req.Host = "keygate.example.com"
		req.Header.Set("Origin", "https://evil.example.com")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.AddCookie(&http.Cookie{Name: "session", Value: "s"})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if ran || w.Code != http.StatusForbidden {
			t.Errorf("ENVIRONMENT=%q: status %d, handler ran %v; want refused", env, w.Code, ran)
		}
		if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Errorf("ENVIRONMENT=%q: Access-Control-Allow-Credentials=%q on a cross-site request, want none", env, got)
		}
	}

	// A genuinely local, loopback BASE_URL in development still gets the
	// relaxed answer, for a Vite dev server on a different port.
	cfg := &config.Config{Environment: "development", BaseURL: "http://localhost:9000"}
	r := gin.New()
	r.Use(corsMiddleware(cfg))
	ran := false
	r.POST("/api/v1/admin/team", func(c *gin.Context) { ran = true; c.Status(http.StatusOK) })
	req := httptest.NewRequest("POST", "/api/v1/admin/team", strings.NewReader(`{}`))
	req.Host = "localhost:9000"
	req.RemoteAddr = "127.0.0.1:50000"
	req.Header.Set("Origin", "http://localhost:5173")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.AddCookie(&http.Cookie{Name: "session", Value: "s"})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if !ran || w.Code != http.StatusOK {
		t.Errorf("loopback dev: status %d, handler ran %v; want the local dev server let through", w.Code, ran)
	}
}

// A dashboard opened at an address that is not BASE_URL, behind a proxy
// that rewrites Host, from a page with no Sec-Fetch-Site (plain HTTP on
// a LAN address) cannot be told from a forgery and is refused; the
// answer names the fix.
func TestMisconfiguredBaseURLIsRefusedWithTheFix(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(corsMiddleware(&config.Config{Environment: "production", BaseURL: "http://localhost:9000"}))
	r.POST("/x", func(c *gin.Context) { c.Status(http.StatusOK) })
	req := httptest.NewRequest("POST", "/x", nil)
	req.Host = "keygate:9000"
	req.Header.Set("Origin", "http://192.168.1.20")
	req.AddCookie(&http.Cookie{Name: "session", Value: "s"})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "set BASE_URL to the address you open it at") {
		t.Errorf("status %d, body %s; want 403 naming BASE_URL", w.Code, w.Body.String())
	}
}
