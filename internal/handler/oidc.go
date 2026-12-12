package handler

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/pkg/response"
)

const (
	oidcCallbackPath = "/api/v1/auth/oidc/callback"
	oidcFlowCookie   = "__Host-keygate_oidc_flow"
	oidcLinkCookie   = "__Host-keygate_oidc_link"
	oidcFlowTTL      = 10 * time.Minute
)

type oidcBrowserClaims struct {
	State    string `json:"state,omitempty"`
	Verifier string `json:"verifier,omitempty"`
	Nonce    string `json:"nonce,omitempty"`
	Email    string `json:"email,omitempty"`
	jwt.RegisteredClaims
}

func (h *AuthHandler) oidcCookieKey(name string) []byte {
	mac := hmac.New(sha256.New, []byte(h.Config.JWTSecret))
	mac.Write([]byte("keygate:portal-oidc-browser:v1:" + name))
	return mac.Sum(nil)
}

func (h *AuthHandler) writeOIDCCookie(c *gin.Context, name string, claims oidcBrowserClaims) error {
	claims.Issuer = h.OIDC.issuer
	claims.Audience = jwt.ClaimStrings{name + ":" + h.OIDC.clientID}
	claims.ExpiresAt = jwt.NewNumericDate(time.Now().Add(oidcFlowTTL))
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(h.oidcCookieKey(name))
	if err != nil {
		return err
	}
	setSecureCookie(c, name, token, int(oidcFlowTTL.Seconds()), "/", true, true)
	return nil
}

func (h *AuthHandler) readOIDCCookie(c *gin.Context, name string) (*oidcBrowserClaims, string, error) {
	if h.OIDC == nil {
		return nil, "", errors.New("OIDC is disabled")
	}
	raw, err := c.Cookie(name)
	if err != nil {
		return nil, "", err
	}
	claims := new(oidcBrowserClaims)
	_, err = jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) {
		return h.oidcCookieKey(name), nil
	}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer(h.OIDC.issuer),
		jwt.WithAudience(name+":"+h.OIDC.clientID), jwt.WithExpirationRequired())
	return claims, raw, err
}

func clearOIDCCookie(c *gin.Context, name string) {
	setSecureCookie(c, name, "", -1, "/", true, true)
}

func (h *AuthHandler) oidcOTPLink(c *gin.Context, email string) (*oidcBrowserClaims, string) {
	link, token, err := h.readOIDCCookie(c, oidcLinkCookie)
	if err != nil || link.Subject == "" || link.Email != email {
		response.Unauthorized(c, "OIDC link expired or email does not match. Start SSO again.")
		return nil, ""
	}
	return link, "oidc:" + hashToken(token) + ":"
}

func (h *AuthHandler) OIDCStart(c *gin.Context) {
	if h.OIDC == nil {
		c.Status(http.StatusNotFound)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	clearOIDCCookie(c, oidcLinkCookie)
	d, err := h.OIDC.metadata(c.Request.Context())
	if err != nil {
		c.Redirect(http.StatusSeeOther, "/login?oidc=failed")
		return
	}
	target, err := h.OIDC.endpoint(d.Authorization)
	if err != nil {
		c.Redirect(http.StatusSeeOther, "/login?oidc=failed")
		return
	}
	flow := oidcBrowserClaims{State: rand.Text(), Verifier: rand.Text() + rand.Text(), Nonce: rand.Text()}
	if err := h.writeOIDCCookie(c, oidcFlowCookie, flow); err != nil {
		response.Internal(c, err)
		return
	}
	challenge := sha256.Sum256([]byte(flow.Verifier))
	query := target.Query()
	query.Set("response_type", "code")
	query.Set("scope", "openid email")
	query.Set("client_id", h.OIDC.clientID)
	query.Set("redirect_uri", h.OIDC.callback)
	query.Set("state", flow.State)
	query.Set("nonce", flow.Nonce)
	query.Set("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:]))
	query.Set("code_challenge_method", "S256")
	target.RawQuery = query.Encode()
	c.Redirect(http.StatusSeeOther, target.String())
}

func (h *AuthHandler) OIDCCallback(c *gin.Context) {
	clearOIDCCookie(c, oidcFlowCookie)
	if h.OIDC == nil {
		c.Status(http.StatusNotFound)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	flow, _, err := h.readOIDCCookie(c, oidcFlowCookie)
	code, state := c.Query("code"), c.Query("state")
	if err != nil || code == "" || state == "" || !hmac.Equal([]byte(state), []byte(flow.State)) {
		c.Redirect(http.StatusSeeOther, "/login?oidc=failed")
		return
	}
	clearOIDCCookie(c, oidcLinkCookie)
	identity, err := h.OIDC.exchange(c.Request.Context(), code, flow.Verifier, flow.Nonce)
	if err != nil {
		c.Redirect(http.StatusSeeOther, "/login?oidc=failed")
		return
	}
	user, err := h.Store.FindOIDCUser(c, identity.Issuer, identity.Subject)
	if err == nil {
		if err := h.issueSession(c, user); err != nil {
			response.Internal(c, err)
			return
		}
		h.auditOIDC(c, user.ID, "login")
		c.Redirect(http.StatusSeeOther, "/portal")
		return
	}
	if !errors.Is(err, sql.ErrNoRows) {
		response.Internal(c, err)
		return
	}
	email := strings.ToLower(strings.TrimSpace(identity.Email))
	address, err := mail.ParseAddress(email)
	if err != nil || address.Address != email || len(email) > 254 {
		c.Redirect(http.StatusSeeOther, "/login?oidc=failed")
		return
	}
	link := oidcBrowserClaims{
		Email: email, RegisteredClaims: jwt.RegisteredClaims{Subject: identity.Subject, ID: rand.Text()},
	}
	if err := h.writeOIDCCookie(c, oidcLinkCookie, link); err != nil {
		response.Internal(c, err)
		return
	}
	c.Redirect(http.StatusSeeOther, "/login?oidc=link")
}

func (h *AuthHandler) auditOIDC(c *gin.Context, userID, action string) {
	h.Store.Audit(c, &model.AuditLog{
		Entity: "session", EntityID: userID, Action: action,
		ActorType: "oidc", ActorID: userID, IPAddress: c.ClientIP(),
	})
}
