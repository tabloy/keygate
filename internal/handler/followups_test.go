package handler

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/service"
)

func runJSON(t *testing.T, method, target, body string, set map[string]any, h func(*gin.Context)) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	var rd *strings.Reader
	if body != "" {
		rd = strings.NewReader(body)
	} else {
		rd = strings.NewReader("")
	}
	c.Request = httptest.NewRequest(method, target, rd)
	if body != "" {
		c.Request.Header.Set("Content-Type", "application/json")
	}
	if u, err := url.Parse(target); err == nil {
		c.Request.URL = u
	}
	for k, v := range set {
		c.Set(k, v)
	}
	h(c)
	return w
}

// The unsubscribe signing key is written by the server the first time a
// follow-up is rendered. The dashboard PUTs back the whole map it GETs,
// so the key must never appear in GET: every settings save would then
// fail with "unknown setting".
func TestSettingsRoundTripAfterUnsubscribeKeyExists(t *testing.T) {
	s := scratchStore(t)
	email := service.NewEmailService("", "", "", "", "", slog.Default(), s)
	if _, err := email.UnsubscribeToken(context.Background(), "a@example.com", "p", model.EmailCategoryNews); err != nil {
		t.Fatal(err)
	}
	h := &AdminHandler{Store: s, Email: email}
	w := runJSON(t, http.MethodGet, "/admin/settings", "", nil, h.GetSettings)
	if w.Code != http.StatusOK {
		t.Fatalf("GET settings: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), service.SettingUnsubscribeKey) {
		t.Fatal("GET settings returns the unsubscribe signing key")
	}
	var got struct {
		Data struct {
			Settings map[string]string `json:"settings"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	got.Data.Settings[service.FollowupSettingPrefix+model.FollowupNotInstalled] = "true"
	got.Data.Settings[service.FollowupDaysSetting(model.FollowupNotInstalled)] = "10, 3"
	body, _ := json.Marshal(map[string]any{"settings": got.Data.Settings})
	w = runJSON(t, http.MethodPut, "/admin/settings", string(body), nil, h.UpdateSettings)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT the GET result back: %d %s", w.Code, w.Body.String())
	}
	if v, _ := s.GetSetting(context.Background(), service.FollowupDaysSetting(model.FollowupNotInstalled)); v != "10,3" {
		t.Fatalf("days stored as %q, want normalised 10,3", v)
	}
	for _, bad := range []map[string]string{
		{service.FollowupDaysSetting(model.FollowupInvitePending): "7"},
		{service.FollowupDaysSetting(model.FollowupWentQuiet): "14,30"},
		{service.SettingNewsAudience: "everyone"},
		{service.SettingCustomerEmailNotice: strings.Repeat("x", 1201)},
		{service.SettingUnsubscribeKey: "00"},
	} {
		body, _ := json.Marshal(map[string]any{"settings": bad})
		if w := runJSON(t, http.MethodPut, "/admin/settings", string(body), nil, h.UpdateSettings); w.Code != http.StatusBadRequest {
			t.Errorf("PUT %v: %d, want 400", bad, w.Code)
		}
	}
}

// Opening the link changes nothing; a POST unsubscribes (one-click,
// form-encoded, no login); a JSON {"state":"yes"} undoes it; a forged
// link is refused.
func TestUnsubscribeLink(t *testing.T) {
	s := scratchStore(t)
	ctx := context.Background()
	email := service.NewEmailService("", "", "", "", "", slog.Default(), s)
	product := &model.Product{Name: "Unsub App", Slug: "unsub", Type: "desktop"}
	if err := s.CreateProduct(ctx, product); err != nil {
		t.Fatal(err)
	}
	tok, err := email.UnsubscribeToken(ctx, "Buyer@Example.com", product.ID, model.EmailCategoryNews)
	if err != nil {
		t.Fatal(err)
	}
	h := &UnsubscribeHandler{Store: s, Email: email}
	target := "/api/v1/email/unsubscribe?t=" + url.QueryEscape(tok)

	w := runJSON(t, http.MethodGet, target, "", nil, h.Get)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "b***@example.com") {
		t.Fatalf("GET: %d %s", w.Code, w.Body.String())
	}
	if p, _ := s.GetEmailPreference(ctx, "buyer@example.com", product.ID, model.EmailCategoryNews); p != nil {
		t.Fatal("opening the link changed the preference")
	}

	// RFC 8058 one-click: a form POST from the mail app.
	wr := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(wr)
	c.Request = httptest.NewRequest(http.MethodPost, target, strings.NewReader("List-Unsubscribe=One-Click"))
	c.Request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	h.Post(c)
	if wr.Code != http.StatusOK {
		t.Fatalf("one-click POST: %d %s", wr.Code, wr.Body.String())
	}
	if p, _ := s.GetEmailPreference(ctx, "buyer@example.com", product.ID, model.EmailCategoryNews); p == nil || p.State != "no" {
		t.Fatalf("after one-click: %+v, want no", p)
	}
	if w := runJSON(t, http.MethodGet, target, "", nil, h.Get); !strings.Contains(w.Body.String(), `"can_undo":true`) {
		t.Fatalf("GET after the link's no: %s", w.Body.String())
	}

	// The link can be forwarded: its undo puts back "no answer", it
	// never records a yes the person did not give.
	if w := runJSON(t, http.MethodPost, target, `{"state":"yes"}`, nil, h.Post); w.Code != http.StatusOK {
		t.Fatalf("undo: %d", w.Code)
	}
	if p, _ := s.GetEmailPreference(ctx, "buyer@example.com", product.ID, model.EmailCategoryNews); p != nil {
		t.Fatalf("after undo with no earlier answer: %+v, want none", p)
	}
	// A second "yes" changes nothing.
	runJSON(t, http.MethodPost, target, `{"state":"yes"}`, nil, h.Post)
	if p, _ := s.GetEmailPreference(ctx, "buyer@example.com", product.ID, model.EmailCategoryNews); p != nil {
		t.Fatalf("repeated undo created %+v", p)
	}
	// Someone who had said yes gets their yes back.
	if _, err := s.SetEmailPreference(ctx, "buyer@example.com", product.ID, model.EmailCategoryNews, "yes", "portal"); err != nil {
		t.Fatal(err)
	}
	runJSON(t, http.MethodPost, target, "", nil, h.Post)
	if w := runJSON(t, http.MethodPost, target, `{"state":"yes"}`, nil, h.Post); w.Code != http.StatusOK {
		t.Fatalf("undo: %d", w.Code)
	}
	if p, _ := s.GetEmailPreference(ctx, "buyer@example.com", product.ID, model.EmailCategoryNews); p == nil || p.State != "yes" {
		t.Fatalf("after undo of an earlier yes: %+v, want yes", p)
	}
	// A "no" given in the portal is not the link's to undo, even when
	// the link had said no first and the portal only repeats it.
	runJSON(t, http.MethodPost, target, "", nil, h.Post)
	if _, err := s.SetEmailPreference(ctx, "buyer@example.com", product.ID, model.EmailCategoryNews, "no", "portal"); err != nil {
		t.Fatal(err)
	}
	runJSON(t, http.MethodPost, target, `{"state":"yes"}`, nil, h.Post)
	if p, _ := s.GetEmailPreference(ctx, "buyer@example.com", product.ID, model.EmailCategoryNews); p == nil || p.State != "no" {
		t.Fatalf("link undid a portal no: %+v", p)
	}
	// ...and the page does not offer an Undo that would do nothing.
	if w := runJSON(t, http.MethodGet, target, "", nil, h.Get); !strings.Contains(w.Body.String(), `"can_undo":false`) {
		t.Fatalf("GET after a portal no offers undo: %s", w.Body.String())
	}
	runJSON(t, http.MethodPost, target, `{"state":"yes"}`, nil, h.Post)

	forged := "/api/v1/email/unsubscribe?t=" + url.QueryEscape(tok[:len(tok)-2]+"AA")
	if w := runJSON(t, http.MethodPost, forged, "", nil, h.Post); w.Code != http.StatusNotFound {
		t.Fatalf("forged link: %d, want 404", w.Code)
	}
}

// The portal switch only covers products the customer holds a licence
// for.
func TestPortalEmailPreferences(t *testing.T) {
	s := scratchStore(t)
	ctx := context.Background()
	product := &model.Product{Name: "Portal App", Slug: "portal-app", Type: "desktop"}
	other := &model.Product{Name: "Other App", Slug: "other-app", Type: "desktop"}
	for _, p := range []*model.Product{product, other} {
		if err := s.CreateProduct(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	plan := &model.Plan{ProductID: product.ID, Name: "P", Slug: "p", LicenseType: "subscription", LicenseModel: "standard"}
	if err := s.CreatePlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateLicense(ctx, &model.License{ProductID: product.ID, PlanID: plan.ID, Email: "me@example.com",
		LicenseKey: "KEY-portal-1", Status: model.StatusActive}); err != nil {
		t.Fatal(err)
	}
	h := &UnsubscribeHandler{Store: s}
	me := map[string]any{"email": "me@example.com"}
	put := func(pid string) int {
		return runJSON(t, http.MethodPut, "/portal/email-preferences",
			`{"product_id":"`+pid+`","category":"reminders","state":"no"}`, me, h.PortalPut).Code
	}
	if code := put(other.ID); code != http.StatusNotFound {
		t.Fatalf("other product: %d, want 404", code)
	}
	if code := put(product.ID); code != http.StatusOK {
		t.Fatalf("own product: %d", code)
	}
	w := runJSON(t, http.MethodGet, "/portal/email-preferences", "", me, h.PortalGet)
	if !strings.Contains(w.Body.String(), `"reminders":"no"`) {
		t.Fatalf("GET after the switch: %s", w.Body.String())
	}
}

// The Emails tab reads these names; a list with nothing in it is [].
func TestCustomerEmailsShape(t *testing.T) {
	s := scratchStore(t)
	ctx := context.Background()
	product := &model.Product{Name: "Shape App", Slug: "shape-app", Type: "desktop"}
	if err := s.CreateProduct(ctx, product); err != nil {
		t.Fatal(err)
	}
	plan := &model.Plan{ProductID: product.ID, Name: "P", Slug: "p", LicenseType: "subscription", LicenseModel: "standard"}
	if err := s.CreatePlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	user := &model.User{Email: "shape@example.com"}
	if err := s.UpsertUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateLicense(ctx, &model.License{ProductID: product.ID, PlanID: plan.ID, UserID: user.ID,
		Email: user.Email, LicenseKey: "KEY-shape-1", Status: model.StatusActive}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := s.CreateRelease(ctx, &model.Release{ProductID: product.ID, Version: "2.0.0", Status: "published",
		PublishedAt: &now}); err != nil {
		t.Fatal(err)
	}
	h := &AdminHandler{Store: s}
	w := runJSON(t, http.MethodGet, "/admin/users/"+user.ID+"/emails", "", nil, func(c *gin.Context) {
		c.Params = gin.Params{{Key: "id", Value: user.ID}}
		h.GetCustomerFollowups(c)
	})
	if w.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{`"preferences":[]`, `"history":[]`, `"invites":[]`, `"version":"2.0.0"`,
		`"license_id":`, `"options":[{"kind":`} {
		if !strings.Contains(body, want) {
			t.Errorf("response lacks %s: %s", want, body)
		}
	}
}

// A key bound to one product must not see other products' customers.
func TestFollowupReachRefusesBoundKey(t *testing.T) {
	s := scratchStore(t)
	h := &AdminHandler{Store: s}
	bound := map[string]any{"api_key": &model.APIKey{ProductID: "some-product"}}
	if w := runJSON(t, http.MethodGet, "/admin/followups/reach?kind=news_release", "", bound, h.GetFollowupReach); w.Code != http.StatusForbidden {
		t.Fatalf("reach with a bound key: %d, want 403", w.Code)
	}
	if w := runJSON(t, http.MethodPost, "/admin/followups/test", `{"kind":"news_release"}`, bound, h.SendFollowupTest); w.Code != http.StatusForbidden {
		t.Fatalf("test send with a bound key: %d, want 403", w.Code)
	}
}

// An address change carries a "no" to the new address, never a "yes".
func TestEmailChangeCarriesOnlyNo(t *testing.T) {
	s := scratchStore(t)
	ctx := context.Background()
	product := &model.Product{Name: "Move App", Slug: "move-app", Type: "desktop"}
	if err := s.CreateProduct(ctx, product); err != nil {
		t.Fatal(err)
	}
	plan := &model.Plan{ProductID: product.ID, Name: "P", Slug: "p", LicenseType: "subscription", LicenseModel: "standard"}
	if err := s.CreatePlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	lic := &model.License{ProductID: product.ID, PlanID: plan.ID, Email: "old@example.com", LicenseKey: "KEY-move-1", Status: model.StatusActive}
	if err := s.CreateLicense(ctx, lic); err != nil {
		t.Fatal(err)
	}
	for cat, state := range map[string]string{model.EmailCategoryNews: "yes", model.EmailCategoryReminders: "no"} {
		if _, err := s.SetEmailPreference(ctx, "old@example.com", product.ID, cat, state, "portal"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB.NewRaw("UPDATE licenses SET email = 'new@example.com' WHERE id = ?", lic.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.GetEmailPreference(ctx, "new@example.com", product.ID, model.EmailCategoryNews); p != nil {
		t.Fatalf("news yes carried to the new address: %+v", p)
	}
	if p, _ := s.GetEmailPreference(ctx, "new@example.com", product.ID, model.EmailCategoryReminders); p == nil || p.State != "no" {
		t.Fatalf("reminders no not carried: %+v", p)
	}
}
