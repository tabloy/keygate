package handler

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tabloy/keygate/internal/config"
)

// OTPVerify must decide whether to welcome from the insert that happened in
// this login, not from the age of the returned row. Two rapid logins therefore
// see one creator even though both read a user less than a minute old.
func TestLoginUserReportsCreationOnlyForFirstLogin(t *testing.T) {
	s := scratchStore(t)
	email := "welcome-once-" + strings.ReplaceAll(time.Now().Format("150405.000000"), ".", "") + "@example.test"
	t.Cleanup(func() { _, _ = s.DB.NewRaw("DELETE FROM users WHERE email = ?", email).Exec(context.Background()) })
	h := &AuthHandler{Store: s, Config: &config.Config{AdminEmails: nil}}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/api/v1/auth/otp/verify", nil)

	first, created, err := h.loginUser(c, email)
	if err != nil || !created {
		t.Fatalf("first login: user=%v created=%v err=%v; want created", first, created, err)
	}
	second, created, err := h.loginUser(c, email)
	if err != nil || created {
		t.Fatalf("second login: user=%v created=%v err=%v; want existing", second, created, err)
	}
	if first.ID != second.ID {
		t.Fatalf("login identities differ: %s != %s", first.ID, second.ID)
	}
}
