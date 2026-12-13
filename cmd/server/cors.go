package main

import (
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/tabloy/keygate/internal/config"
	"github.com/tabloy/keygate/pkg/response"
)

// corsMiddleware guards the session against cross-site request forgery
// and lets the dashboard's own origin read the API.
//
// Unless this is genuine loopback dev (see Config.IsDevLoginAllowed), a
// write that carries the session (or refresh) cookie is refused unless
// the browser says it comes from this origin, by net/http's
// CrossOriginProtection: Sec-Fetch-Site, which every current browser
// sends and which tells scheme and port apart, else the Origin against
// the Host (or BASE_URL's origin). The cookie is SameSite=Lax, which a
// page on a sibling subdomain still gets, and a JSON handler reads a
// text/plain body that needs no preflight, so the CORS answer alone did
// not stop a forged write. A request without the cookie has nothing to
// forge: API keys, apps (a Tauri webview sends its own Origin) and
// Stripe authenticate in the request itself.
//
// The same gate guards the CORS answer below: ENVIRONMENT defaults to
// "development" when unset, and "staging" is an accepted value too, so
// gating this on "not production" let any publicly reachable server
// left in either state skip the check above and reflect any Origin
// with Access-Control-Allow-Credentials - letting a same-site page
// read or write an authenticated session. Only a BASE_URL that is
// actually this machine gets the relaxed, credentialed answer.
func corsMiddleware(cfg *config.Config) gin.HandlerFunc {
	csrf := http.NewCrossOriginProtection()
	// BASE_URL's origin as a browser writes it: lower case, no default
	// port (an IPv6 host keeps its brackets).
	if u, err := url.Parse(cfg.BaseURL); err == nil && u.Host != "" {
		scheme, host := strings.ToLower(u.Scheme), strings.ToLower(u.Host)
		if (scheme == "https" && u.Port() == "443") || (scheme == "http" && u.Port() == "80") {
			host = strings.TrimSuffix(host, ":"+u.Port())
		}
		_ = csrf.AddTrustedOrigin(scheme + "://" + host)
	}
	return func(c *gin.Context) {
		// Gated on anything but genuine loopback dev, not merely
		// "not production": ENVIRONMENT defaults to "development" if
		// unset, and "staging" is an accepted value too, so either
		// one left running on a reachable host used to skip the CSRF
		// check entirely and reflect any Origin with credentials
		// below - the exact pattern that lets a same-site page read
		// or write an authenticated admin session. Loopback dev is
		// the one case worth the trade for a local Vite server on a
		// different port.
		if !cfg.IsDevLoginAllowed() && carriesSession(c.Request) {
			if err := csrf.Check(c.Request); err != nil {
				// The usual cause, when it is not an attack, is a
				// BASE_URL that is not the address the browser opened,
				// behind a proxy that rewrites Host: say so, in the log
				// and in the answer.
				slog.Warn("cross-origin request refused", "origin", c.GetHeader("Origin"), "host", c.Request.Host, "base_url", cfg.BaseURL)
				response.Err(c, http.StatusForbidden, "FORBIDDEN",
					"cross-origin request refused; if this is your own dashboard, set BASE_URL to the address you open it at")
				c.Abort()
				return
			}
		}
		if origin := c.GetHeader("Origin"); origin != "" {
			if !cfg.IsDevLoginAllowed() && origin != cfg.BaseURL {
				if c.Request.Method == http.MethodOptions {
					response.Err(c, http.StatusForbidden, "FORBIDDEN", "origin not allowed")
					c.Abort()
					return
				}
				c.Next()
				return
			}
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Access-Control-Allow-Methods", "GET,POST,PUT,PATCH,DELETE,OPTIONS")
			c.Header("Access-Control-Allow-Headers", "Authorization,Content-Type")
			c.Header("Access-Control-Allow-Credentials", "true")
			if c.Request.Method == http.MethodOptions {
				c.AbortWithStatus(http.StatusNoContent)
				return
			}
		}
		c.Next()
	}
}

// carriesSession reports whether a request carries a cookie that signs
// it in (see AuthHandler.issueSession).
func carriesSession(r *http.Request) bool {
	for _, name := range []string{"session", "refresh_token"} {
		if ck, err := r.Cookie(name); err == nil && ck.Value != "" {
			return true
		}
	}
	return false
}
