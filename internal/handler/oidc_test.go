package handler

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"github.com/tabloy/keygate/internal/config"
)

func TestOIDCCookieExpiryAndPurpose(t *testing.T) {
	h := &AuthHandler{Config: &config.Config{JWTSecret: "test-key"}, OIDC: newTestOIDCProvider(t, "test@example.com")}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	if err := h.writeOIDCCookie(c, oidcFlowCookie, oidcBrowserClaims{State: "state"}); err != nil {
		t.Fatal(err)
	}
	flow := w.Result().Cookies()[0]
	if !flow.Secure || !flow.HttpOnly || flow.SameSite != http.SameSiteLaxMode || flow.MaxAge != 600 {
		t.Fatalf("unexpected cookie attributes: %v", flow)
	}
	read := func(name, value string) error {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		c.Request.AddCookie(&http.Cookie{Name: name, Value: value})
		_, _, err := h.readOIDCCookie(c, name)
		return err
	}
	if err := read(oidcFlowCookie, flow.Value); err != nil {
		t.Fatal(err)
	}
	if err := read(oidcLinkCookie, flow.Value); err == nil {
		t.Fatal("flow cookie accepted as pending link")
	}
	claims := oidcBrowserClaims{RegisteredClaims: jwt.RegisteredClaims{
		Issuer: h.OIDC.issuer, Audience: jwt.ClaimStrings{oidcFlowCookie + ":" + h.OIDC.clientID},
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Minute)),
	}}
	expired, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(h.oidcCookieKey(oidcFlowCookie))
	if err != nil {
		t.Fatal(err)
	}
	if err := read(oidcFlowCookie, expired); err == nil {
		t.Fatal("expired cookie accepted")
	}
}

func TestPortalOIDCRequiresOTPOnlyForFirstLink(t *testing.T) {
	f := newSignupFixture(t, nil)
	email := strings.ToLower(rand.Text()) + "@example.com"
	f.h.OIDC = newTestOIDCProvider(t, email)
	router := gin.New()
	router.GET(oidcCallbackPath, f.h.OIDCCallback)
	router.POST("/api/v1/auth/otp/send", f.h.OTPSend)
	router.POST("/api/v1/auth/otp/verify", f.h.OTPVerify)

	callback := func(token, state, code string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?code="+code+"&state="+state, nil)
		req.AddCookie(&http.Cookie{Name: oidcFlowCookie, Value: token})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	start := func() string {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		if err := f.h.writeOIDCCookie(c, oidcFlowCookie, oidcBrowserClaims{
			State: "state", Verifier: "verifier", Nonce: "nonce",
		}); err != nil {
			t.Fatal(err)
		}
		return w.Result().Cookies()[0].Value
	}
	cookie := func(w *httptest.ResponseRecorder, name string) *http.Cookie {
		for _, c := range w.Result().Cookies() {
			if c.Name == name && c.Value != "" {
				return c
			}
		}
		return nil
	}

	token := start()
	badState := callback(token, "wrong", "test-code")
	if badState.Header().Get("Location") != "/login?oidc=failed" ||
		!strings.Contains(badState.Header().Get("Set-Cookie"), "Max-Age=0") {
		t.Fatalf("bad state should clear the flow cookie: %d %v", badState.Code, badState.Header())
	}
	first := callback(start(), "state", "test-code")
	link := cookie(first, oidcLinkCookie)
	if first.Header().Get("Location") != "/login?oidc=link" || link == nil || cookie(first, "session") != nil {
		t.Fatalf("first callback should require OTP: %d %s", first.Code, first.Header().Get("Location"))
	}
	send := func(link *http.Cookie) string {
		t.Helper()
		var log bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
		defer slog.SetDefault(previous)
		body := `{"email":"` + email + `"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/otp/send", strings.NewReader(body))
		if link != nil {
			req = httptest.NewRequest(http.MethodPost, "/api/v1/auth/otp/send",
				strings.NewReader(`{"email":"`+email+`","link_oidc":true}`))
			req.AddCookie(link)
		}
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		var event struct{ Code string }
		if err := json.Unmarshal(log.Bytes(), &event); w.Code != http.StatusOK || err != nil || event.Code == "" {
			t.Fatalf("OTP send failed: status %d, log decode error %v", w.Code, err)
		}
		return event.Code
	}
	verify := func(link *http.Cookie, code string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"email": email, "code": code, "link_oidc": link != nil})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/otp/verify", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if link != nil {
			req.AddCookie(link)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	code := send(nil)
	if w := verify(link, "invalid"); w.Code != http.StatusUnauthorized || cookie(w, "session") != nil {
		t.Fatalf("invalid OTP outcome: %d %s", w.Code, w.Body)
	}
	if w := verify(link, code); w.Code != http.StatusUnauthorized {
		t.Fatalf("unscoped OTP should not link an identity: %d %s", w.Code, w.Body)
	}
	if w := verify(nil, code); w.Code != http.StatusOK {
		t.Fatalf("regular OTP should still sign in normally: %d %s", w.Code, w.Body)
	}
	code = send(link)
	if w := verify(nil, code); w.Code != http.StatusUnauthorized {
		t.Fatalf("link OTP should not sign in without linking: %d %s", w.Code, w.Body)
	}
	if w := verify(link, code); w.Code != http.StatusOK || cookie(w, "session") == nil {
		t.Fatalf("valid OTP outcome: %d %s", w.Code, w.Body)
	}
	second := callback(start(), "state", "changed-email")
	session := cookie(second, "session")
	if second.Header().Get("Location") != "/portal" || session == nil {
		t.Fatalf("linked callback should issue a session: %d %s", second.Code, second.Header().Get("Location"))
	}
	claims := jwt.MapClaims{}
	_, err := jwt.ParseWithClaims(session.Value, claims, func(*jwt.Token) (any, error) {
		return []byte(f.h.Config.JWTSecret), nil
	}, jwt.WithValidMethods([]string{"HS256"}))
	if err != nil || claims["email"] != email {
		t.Fatalf("session should keep original Keygate email: %v, %v", claims["email"], err)
	}
}
