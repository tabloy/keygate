package handler

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
	"github.com/tabloy/keygate/pkg/response"
)

// OTPSend handles POST /api/v1/auth/otp/send
func (h *AuthHandler) OTPSend(c *gin.Context) {
	var req struct {
		Email    string `json:"email" binding:"required,email"`
		LinkOIDC bool   `json:"link_oidc"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "valid email is required")
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	if req.LinkOIDC {
		link, prefix := h.oidcOTPLink(c, email)
		if link != nil {
			h.sendScopedCode(c, email, true, prefix)
		}
		return
	}
	h.sendCode(c, email, true)
}

// sendCode mails email a login code and writes the response. gated
// applies the signup_mode gate; self sign-up passes false, because
// claiming a licence on a plan the operator opened is itself the
// sign-up that gate is about.
func (h *AuthHandler) sendCode(c *gin.Context, email string, gated bool) {
	h.sendScopedCode(c, email, gated, "")
}

func (h *AuthHandler) sendScopedCode(c *gin.Context, email string, gated bool, prefix string) {
	// Whether a code can be mailed is read first. If the settings cannot
	// be read (a DB blip, a secret that will not decrypt) nothing can be
	// sent, and the code must not fall back to the log either: that would
	// leak a live login code on an infra hiccup. So the caller hears it
	// now, the same for every address, and no code is stored to count
	// against the three an address gets per ten minutes.
	emailConfigured := false
	if h.Email != nil {
		configured, err := h.Email.Configured()
		if err != nil {
			slog.Error("otp email config unavailable; code not sent", "email", email, "error", err)
			response.Err(c, http.StatusServiceUnavailable, "EMAIL_UNAVAILABLE",
				"login email is temporarily unavailable, please try again shortly")
			return
		}
		emailConfigured = configured
	}

	// Rate limit: max 3 OTP requests per email per 10 minutes
	count, err := h.Store.CountRecentOTPCodes(c, email)
	if err != nil {
		response.Internal(c, err)
		return
	}
	if count >= store.OTPCodesPerWindow {
		h.otpRateLimited(c)
		return
	}

	allowed := !gated || h.signupAllowed(c, email)

	code := generateOTPCode()
	codeHash := hashOTPCode(code)
	if !allowed {
		// Store a code nothing can ever present. A blocked request has
		// to leave the same trace as a real one: the rate limit above
		// counts rows, so skipping the write made the limiter itself
		// the oracle the generic response is meant to prevent — a
		// known address answers 429 on the fourth try, a stranger
		// answers 200 forever. The hash of 32 random bytes is not the
		// hash of any six-digit code, so the row cannot be guessed
		// into a login even by accident.
		codeHash = unguessableCodeHash()
	}

	otp := &model.OTPCode{
		Email:     email,
		CodeHash:  prefix + codeHash,
		ExpiresAt: time.Now().Add(10 * time.Minute),
	}
	// The count above only spares the work for an address already over
	// the limit. Parallel requests all pass it, so storing the code
	// checks the limit again under a lock.
	stored, err := h.Store.CreateOTPCodeWithinLimit(c, otp)
	if err != nil {
		response.Internal(c, err)
		return
	}
	if !stored {
		h.otpRateLimited(c)
		return
	}

	if !allowed {
		// The one thing that does not happen is the mail. Saying "no
		// license for that address" would answer the same question out
		// loud; the operator sees the block in the logs instead.
		slog.Warn("otp send blocked: signups restricted to licensed emails",
			"email", email, "ip", c.ClientIP())
		response.OK(c, gin.H{"status": "sent"})
		return
	}

	logCodeFallback := func() {
		slog.Warn("SMTP not configured — OTP code printed to log (configure SMTP for email delivery)",
			"email", email, "code", code)
	}
	if emailConfigured {
		h.Email.SendOTPCode(email, code)
	} else {
		logCodeFallback()
	}

	response.OK(c, gin.H{"status": "sent"})
}

// otpRateLimited writes the 429 for an address that has used up its codes.
func (h *AuthHandler) otpRateLimited(c *gin.Context) {
	// The window is ten minutes; waiting that long always clears it.
	c.Header("Retry-After", "600")
	response.Err(c, 429, "RATE_LIMITED", "too many code requests, try again later")
}

// OTPVerify handles POST /api/v1/auth/otp/verify
func (h *AuthHandler) OTPVerify(c *gin.Context) {
	var req struct {
		Email    string `json:"email" binding:"required,email"`
		Code     string `json:"code" binding:"required"`
		LinkOIDC bool   `json:"link_oidc"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "email and code are required")
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	var link *oidcBrowserClaims
	var prefix string
	if req.LinkOIDC {
		link, prefix = h.oidcOTPLink(c, email)
		if link == nil {
			return
		}
	}
	if !h.checkScopedCode(c, email, strings.TrimSpace(req.Code), prefix) {
		return
	}

	// Gate the creating half as well. A code minted before the operator
	// switched the setting on would otherwise still mint an account.
	if !h.signupAllowed(c, email) {
		response.Unauthorized(c, "invalid or expired code")
		return
	}

	user, err := h.loginUser(c, email)
	if err != nil {
		response.Internal(c, err)
		return
	}
	if link != nil {
		if err := h.Store.LinkOIDCIdentity(c, link.Issuer, link.Subject, user); err != nil {
			if errors.Is(err, store.ErrOIDCIdentityLinked) {
				clearOIDCCookie(c, oidcLinkCookie)
				response.Conflict(c, "OIDC_IDENTITY_LINKED", "SSO identity already linked", nil)
			} else {
				response.Internal(c, err)
			}
			return
		}
		clearOIDCCookie(c, oidcLinkCookie)
		h.auditOIDC(c, user.ID, "link")
	}

	// Welcome email for new users
	if h.Email != nil && time.Since(user.CreatedAt) < time.Minute {
		h.Email.SendWelcome(user.Email, user.Name)
	}

	if !h.startSession(c, user) {
		return
	}

	response.OK(c, gin.H{
		"status": "ok", "email": user.Email, "name": user.Name,
		"is_admin": user.IsAdmin(), "role": user.Role,
	})
}

// checkCode checks code against the newest valid code mailed to email
// and uses it up. On failure it writes the 401 and returns false.
func (h *AuthHandler) checkCode(c *gin.Context, email, code string) bool {
	return h.checkScopedCode(c, email, code, "")
}

func (h *AuthHandler) checkScopedCode(c *gin.Context, email, code, prefix string) bool {
	otp, err := h.Store.FindLatestValidScopedOTPCode(c, email, prefix)

	// Always perform hash comparison to prevent timing-based email enumeration
	expectedHash := prefix + hashOTPCode("") // dummy
	otpID := ""
	attempts := 0
	if err == nil && otp != nil {
		// The guess spends one of the code's attempts before it is
		// compared, so the limit holds under parallel guesses.
		n, claimed, cerr := h.Store.ClaimOTPAttempt(c, otp.ID)
		if cerr != nil {
			response.Internal(c, cerr)
			return false
		}
		if claimed {
			expectedHash = otp.CodeHash
			otpID = otp.ID
			attempts = n
		} else {
			attempts = store.MaxOTPAttempts
		}
	}

	codeMatch := hmac.Equal([]byte(prefix+hashOTPCode(code)), []byte(expectedHash))

	if !codeMatch || otpID == "" {
		if store.MaxOTPAttempts-attempts <= 0 {
			response.Unauthorized(c, "too many attempts, request a new code")
		} else {
			response.Unauthorized(c, "invalid or expired code")
		}
		return false
	}

	// Two requests carrying the same code both get past the compare
	// above; only the one that flips the row to used goes on.
	if h.beforeConsumeCode != nil {
		h.beforeConsumeCode()
	}
	consumed, err := h.Store.ConsumeOTPCode(c, otpID)
	if err != nil {
		response.Internal(c, err)
		return false
	}
	if !consumed {
		response.Unauthorized(c, "invalid or expired code")
		return false
	}
	return true
}

// loginUser returns the account for email, creating it on first login
// and promoting it when the address is in ADMIN_EMAILS.
func (h *AuthHandler) loginUser(c *gin.Context, email string) (*model.User, error) {
	if err := h.Store.UpsertUser(c, &model.User{Email: email}); err != nil {
		return nil, err
	}
	user, err := h.Store.FindUserByEmail(c, email)
	if err != nil {
		return nil, err
	}
	if h.Config.IsAdminEmail(user.Email) && user.Role == model.RoleUser {
		if role, err := h.Store.PromoteAdminEmail(c, user.ID); err == nil {
			user.Role = role
		}
	}
	return user, nil
}

// startSession signs user in after a code login and records it. If
// the session cannot be stored it writes the 500 and returns false.
func (h *AuthHandler) startSession(c *gin.Context, user *model.User) bool {
	if err := h.issueSession(c, user); err != nil {
		response.Internal(c, err)
		return false
	}

	h.Store.Audit(c, &model.AuditLog{
		Entity: "session", EntityID: user.ID, Action: "login",
		ActorType: "otp", ActorID: user.ID, IPAddress: c.ClientIP(),
		Changes: map[string]any{"email": user.Email},
	})
	return true
}

// signupAllowed reports whether email may receive a login code.
//
// Default (signup_mode unset or "open") is what Keygate has always
// done: anyone can ask for a code and an account is created on first
// login. Operators who sell to a known customer list can set
// "licensed_only", after which a code only goes to an address that
// already has an account or holds a license — so the endpoint can no
// longer be pointed at arbitrary strangers.
//
// Existing accounts keep working either way: the restriction is on
// creating accounts, not on logging into one that already exists.
func (h *AuthHandler) signupAllowed(c *gin.Context, email string) bool {
	mode, err := h.Store.GetSetting(c, "signup_mode")
	if err != nil {
		// No row is the normal state of an install that never touched
		// the setting, and it means open sign-ups. Any other error is
		// an unread setting, not a known one: treat it the way the
		// lookup below is treated rather than assuming the permissive
		// answer.
		if !errors.Is(err, sql.ErrNoRows) {
			slog.Error("signup gate: reading signup_mode failed", "error", err)
			return false
		}
		return true
	}
	if mode != "licensed_only" {
		return true
	}
	known, err := h.Store.HasAccountOrLicense(c, email)
	if err != nil {
		// Fail closed: this is the gate that stops the endpoint from
		// mailing strangers, and a lookup that did not run is not an
		// answer. The caller still gets the same "sent" reply, so the
		// operator has to find this in the log.
		slog.Error("signup gate lookup failed", "email", email, "error", err)
		return false
	}
	return known
}

// unguessableCodeHash returns a code_hash no submitted code can match:
// the preimage is 32 random bytes, not a six-digit string.
func unguessableCodeHash() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand does not fail in practice; if it ever does, a
		// constant is still not a valid six-digit code's hash.
		return hex.EncodeToString(sha256.New().Sum(nil))
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func generateOTPCode() string {
	n, _ := rand.Int(rand.Reader, big.NewInt(1000000))
	return fmt.Sprintf("%06d", n.Int64())
}

func hashOTPCode(code string) string {
	h := sha256.Sum256([]byte(code))
	return hex.EncodeToString(h[:])
}
