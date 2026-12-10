package handler

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/tabloy/keygate/internal/config"
	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/service"
	"github.com/tabloy/keygate/internal/store"
)

// Opening an invitation shows it and changes nothing; accepting it
// joins the licence but signs no one in (#234): the link may have been
// forwarded, and a session would hand over the whole account.
func TestInvitePreviewAndAccept(t *testing.T) {
	p := newPortalTeam(t)
	f, lic := p.f, p.f.licA
	h := &AuthHandler{Store: f.s, Config: &config.Config{Environment: "development", BaseURL: "http://localhost:9000", JWTSecret: "invite-test"}}
	svc := service.NewSeatService(f.s, nil, nil, slog.Default(), "")

	invite := func(who string, expires time.Time) (string, *model.Seat) {
		t.Helper()
		plain, hash := store.GenerateSeatInviteToken()
		seat := &model.Seat{LicenseID: lic.ID, Email: who + "-inv-" + f.suffix + "@example.com", Role: "member",
			InviteTokenHash: hash, InviteExpiresAt: &expires}
		if _, _, err := f.s.AddSeatWithinLimit(f.ctx, seat, 0); err != nil {
			t.Fatal(err)
		}
		return plain, seat
	}
	post := func(fn gin.HandlerFunc, token string) (*httptest.ResponseRecorder, map[string]any) {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/invites", strings.NewReader(`{"token":"`+token+`"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		fn(c)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w, out
	}
	data := func(out map[string]any) map[string]any { d, _ := out["data"].(map[string]any); return d }

	plain, seat := invite("dana", time.Now().Add(time.Hour))

	// Opened twice (a mail scanner, then the person): still open.
	for i := 0; i < 2; i++ {
		w, out := post(h.PreviewInvite(svc), plain)
		if w.Code != http.StatusOK || data(out)["email"] != seat.Email || data(out)["product_name"] != f.prodA.Name {
			t.Fatalf("preview %d = %d %v, want 200 with the invitee and product", i, w.Code, out)
		}
	}
	if got, _ := f.s.FindSeatByEmail(f.ctx, lic.ID, seat.Email); got.AcceptedAt != nil {
		t.Fatal("previewing accepted the invitation")
	}

	w, out := post(h.AcceptInvite(svc), plain)
	if w.Code != http.StatusOK || data(out)["email"] != seat.Email {
		t.Fatalf("accept = %d %v, want 200", w.Code, out)
	}
	if cookies := w.Result().Cookies(); len(cookies) != 0 {
		t.Fatalf("accepting set %d cookies; it must not sign anyone in", len(cookies))
	}
	if got, _ := f.s.FindSeatByEmail(f.ctx, lic.ID, seat.Email); got.AcceptedAt == nil {
		t.Fatal("accept did not join the seat")
	}

	invalid := func(name, token string) {
		t.Helper()
		w, out := post(h.PreviewInvite(svc), token)
		if w.Code != http.StatusNotFound || errCode(out) != "SEAT_INVITE_INVALID" {
			t.Fatalf("preview %s = %d %v, want 404 SEAT_INVITE_INVALID", name, w.Code, out)
		}
	}
	invalid("an accepted invitation", plain)
	invalid("an unknown token", strings.Repeat("ab", 32))

	expired, _ := invite("erin", time.Now().Add(-time.Minute))
	invalid("an expired invitation", expired)

	gone, goneSeat := invite("gail", time.Now().Add(time.Hour))
	if _, err := f.s.DB.NewRaw("UPDATE seats SET removed_at = now() WHERE id = ?", goneSeat.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	invalid("a cancelled invitation", gone)

	held, _ := invite("finn", time.Now().Add(time.Hour))
	if _, err := f.s.DB.NewRaw("UPDATE licenses SET status = ? WHERE id = ?", model.StatusSuspended, lic.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	invalid("an invitation to a suspended licence", held)
	if _, err := f.s.DB.NewRaw("UPDATE licenses SET status = ? WHERE id = ?", model.StatusActive, lic.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	// Previewing a suspended licence's invitation used nothing up.
	if w, _ := post(h.PreviewInvite(svc), held); w.Code != http.StatusOK {
		t.Fatalf("the invitation was spent by a preview: %d", w.Code)
	}
}
