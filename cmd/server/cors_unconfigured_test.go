package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/tabloy/keygate/internal/config"
)

// A server started with no configuration has ENVIRONMENT=development and
// BASE_URL=http://localhost:9000, yet may be reachable from anywhere. A
// visitor from elsewhere, direct or through a proxy on the same machine,
// does not get the local development answer.
func TestUnconfiguredServerIsGuardedForRemoteVisitors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for name, tc := range map[string]struct{ host, peer, forwarded string }{
		"direct":             {"keygate.example.com", "203.0.113.7:50000", ""},
		"proxy keeps host":   {"keygate.example.com", "127.0.0.1:50000", ""},
		"proxy says for who": {"localhost:9000", "127.0.0.1:50000", "203.0.113.7"},
	} {
		t.Run(name, func(t *testing.T) {
			r := gin.New()
			r.Use(corsMiddleware(&config.Config{Environment: "development", BaseURL: "http://localhost:9000"}))
			ran := false
			r.POST("/api/v1/admin/team", func(c *gin.Context) { ran = true; c.Status(http.StatusOK) })
			req := httptest.NewRequest("POST", "/api/v1/admin/team", strings.NewReader(`{}`))
			req.Host, req.RemoteAddr = tc.host, tc.peer
			if tc.forwarded != "" {
				req.Header.Set("X-Forwarded-For", tc.forwarded)
			}
			req.Header.Set("Origin", "https://evil.example.com")
			req.Header.Set("Sec-Fetch-Site", "same-site")
			req.AddCookie(&http.Cookie{Name: "session", Value: "s"})
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if ran || w.Code != http.StatusForbidden || w.Header().Get("Access-Control-Allow-Credentials") != "" {
				t.Errorf("status %d, handler ran %v, credentials %q; want refused", w.Code, ran, w.Header().Get("Access-Control-Allow-Credentials"))
			}
		})
	}
}
