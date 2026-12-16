package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/service"
	"github.com/tabloy/keygate/internal/store"
	"github.com/tabloy/keygate/pkg/apperr"
)

// apiFixture is a store with two products, each with a plan and a
// licence, for the admin API checks below.
type apiFixture struct {
	t      *testing.T
	s      *store.Store
	ctx    context.Context
	suffix string
	prodA  *model.Product
	prodB  *model.Product
	planA  *model.Plan
	planB  *model.Plan
	licA   *model.License
	licB   *model.License
}

func newAPIFixture(t *testing.T) *apiFixture {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("skipping integration test: TEST_DATABASE_URL not set")
	}
	s, err := store.New(dsn)
	if err != nil {
		t.Skipf("skipping integration test: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.RunMigrations("../../db/migrations"); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	gin.SetMode(gin.TestMode)
	f := &apiFixture{t: t, s: s, ctx: context.Background(), suffix: strings.ReplaceAll(time.Now().Format("150405.000000"), ".", "")}
	mk := func(name string) (*model.Product, *model.Plan, *model.License) {
		p := &model.Product{Name: name, Slug: "api-" + name + "-" + f.suffix, Type: "desktop"}
		if err := s.CreateProduct(f.ctx, p); err != nil {
			t.Fatalf("create product: %v", err)
		}
		pl := &model.Plan{ProductID: p.ID, Name: "Std", Slug: "api-std-" + name + "-" + f.suffix, LicenseType: "perpetual",
			LicenseModel: "standard", MaxActivations: 3, Active: true}
		if err := s.CreatePlan(f.ctx, pl); err != nil {
			t.Fatalf("create plan: %v", err)
		}
		l := &model.License{ProductID: p.ID, PlanID: pl.ID, Email: name + "-" + f.suffix + "@example.com",
			LicenseKey: "KEY-API-" + name + "-" + f.suffix, Status: model.StatusActive}
		if err := s.CreateLicense(f.ctx, l); err != nil {
			t.Fatalf("create license: %v", err)
		}
		return p, pl, l
	}
	f.prodA, f.planA, f.licA = mk("a")
	f.prodB, f.planB, f.licB = mk("b")
	return f
}

// call runs a handler with a JSON body and returns the status and the
// decoded envelope. key, when set, is the API key the request came with.
func (f *apiFixture) call(fn gin.HandlerFunc, method, target, body string, key *model.APIKey, params ...gin.Param) (int, map[string]any) {
	f.t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, target, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = params
	if key != nil {
		c.Set("api_key", key)
	}
	fn(c)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	// c.Writer, not the recorder: a 204 writes no body, so the recorder
	// never sees its status.
	return c.Writer.Status(), out
}

func errCode(out map[string]any) string {
	e, _ := out["error"].(map[string]any)
	code, _ := e["code"].(string)
	return code
}

// The export carries every plaintext key, so a key bound to one product
// exports that product's licences only, like the list does.
func TestExportLicensesHonoursKeyBinding(t *testing.T) {
	f := newAPIFixture(t)
	h := &AdminHandler{Store: f.s}
	bound := &model.APIKey{ProductID: f.prodA.ID, Scopes: []string{model.ScopeLicensesWrite}}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/admin/licenses/export?format=json", nil)
	c.Set("api_key", bound)
	h.ExportLicenses(c)
	if w.Code != http.StatusOK {
		t.Fatalf("bound export = %d: %s", w.Code, w.Body.String())
	}
	var rows []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
		var env struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode export: %v: %s", err, w.Body.String())
		}
		rows = env.Data
	}
	if len(rows) == 0 {
		t.Fatalf("bound export returned no rows: %s", w.Body.String())
	}
	for _, r := range rows {
		if r["license_key"] == f.licB.LicenseKey || r["id"] == f.licB.ID {
			t.Fatalf("bound key exported another product's licence: %v", r)
		}
	}

	code, out := f.call(h.ExportLicenses, http.MethodGet, "/admin/licenses/export?format=json&product_id="+f.prodB.ID, "", bound)
	if code != http.StatusForbidden || errCode(out) != "PRODUCT_SCOPE_MISMATCH" {
		t.Fatalf("bound export of another product = %d %v, want 403 PRODUCT_SCOPE_MISMATCH", code, out)
	}
}

// An admin key reaches every product, so it cannot be bound to one;
// the narrow scopes still can.
func TestAdminKeyCannotBeBound(t *testing.T) {
	f := newAPIFixture(t)
	h := &AdminHandler{Store: f.s}
	code, _ := f.call(h.CreateAPIKey, http.MethodPost, "/admin/api-keys",
		`{"name":"bound admin","product_id":"`+f.prodA.ID+`","scopes":["admin"]}`, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("bound admin key = %d, want 400", code)
	}
	code, out := f.call(h.CreateAPIKey, http.MethodPost, "/admin/api-keys",
		`{"name":"bound ci","product_id":"`+f.prodA.ID+`","scopes":["licenses:write"]}`, nil)
	if code != http.StatusCreated {
		t.Fatalf("bound licenses:write key = %d %v, want 201", code, out)
	}
	id, _ := out["data"].(map[string]any)["id"].(string)
	if code, _ := f.call(h.DeleteAPIKey, http.MethodDelete, "/admin/api-keys/"+id, "", nil, gin.Param{Key: "id", Value: id}); code != http.StatusNoContent {
		t.Fatalf("delete key = %d, want 204", code)
	}
	if code, _ := f.call(h.DeleteAPIKey, http.MethodDelete, "/admin/api-keys/"+id, "", nil, gin.Param{Key: "id", Value: id}); code != http.StatusNotFound {
		t.Fatalf("delete missing key = %d, want 404", code)
	}
}

// An addon attaches only to a licence of its own product, an unknown one
// is a 404 rather than a 500, and attaching twice returns the stored row.
func TestAddLicenseAddonValidates(t *testing.T) {
	f := newAPIFixture(t)
	h := &AdminHandler{Store: f.s}
	mkAddon := func(p *model.Product, feature string) *model.Addon {
		a := &model.Addon{ProductID: p.ID, Name: feature, Slug: feature + "-" + f.suffix, Feature: feature,
			ValueType: "bool", Value: "true", Active: true}
		if err := f.s.CreateAddon(f.ctx, a); err != nil {
			t.Fatalf("create addon: %v", err)
		}
		return a
	}
	own, other := mkAddon(f.prodA, "own"), mkAddon(f.prodB, "other")
	lic := gin.Param{Key: "id", Value: f.licA.ID}
	post := func(addonID string) (int, map[string]any) {
		return f.call(h.AddLicenseAddon, http.MethodPost, "/admin/licenses/x/addons", `{"addon_id":"`+addonID+`"}`, nil, lic)
	}

	if code, out := post("no-such-addon"); code != http.StatusNotFound {
		t.Errorf("unknown addon = %d %v, want 404", code, out)
	}
	if code, out := post(other.ID); code != http.StatusBadRequest || errCode(out) != "ADDON_PRODUCT_MISMATCH" {
		t.Errorf("other product's addon = %d %v, want 400 ADDON_PRODUCT_MISMATCH", code, out)
	}
	code, out := post(own.ID)
	if code != http.StatusCreated {
		t.Fatalf("attach = %d %v, want 201", code, out)
	}
	firstID := out["data"].(map[string]any)["id"]
	code, out = post(own.ID)
	if code != http.StatusOK || out["data"].(map[string]any)["id"] != firstID {
		t.Errorf("attach again = %d %v, want 200 with id %v", code, out, firstID)
	}
	addons, _, err := f.s.ListLicenseAddons(f.ctx, f.licA.ID, store.All)
	if err != nil || len(addons) != 1 || addons[0].ID != firstID {
		t.Errorf("stored attachments = %v (%v), want one with id %v", addons, err, firstID)
	}

	rm := func() int {
		code, _ := f.call(h.RemoveLicenseAddon, http.MethodDelete, "/", "", nil, lic, gin.Param{Key: "addon_id", Value: own.ID})
		return code
	}
	if code := rm(); code != http.StatusNoContent {
		t.Errorf("remove = %d, want 204", code)
	}
	if code := rm(); code != http.StatusNotFound {
		t.Errorf("remove again = %d, want 404", code)
	}
}

// A duplicate on update is a 409 as on create, and a missing parent a
// 404, never a 500.
func TestCatalogConflictsAreNotInternal(t *testing.T) {
	f := newAPIFixture(t)
	h := &AdminHandler{Store: f.s, FeedURLTTL: time.Hour}
	id := func(v string) gin.Param { return gin.Param{Key: "id", Value: v} }

	if code, out := f.call(h.UpdateProduct, http.MethodPut, "/", `{"slug":"`+f.prodB.Slug+`"}`, nil, id(f.prodA.ID)); code != http.StatusConflict || errCode(out) != "DUPLICATE" {
		t.Errorf("product slug taken = %d %v, want 409 DUPLICATE", code, out)
	}
	other := &model.Plan{ProductID: f.prodA.ID, Name: "Other", Slug: "api-other-" + f.suffix, LicenseType: "perpetual",
		LicenseModel: "standard", MaxActivations: 1, Active: true}
	if err := f.s.CreatePlan(f.ctx, other); err != nil {
		t.Fatal(err)
	}
	if code, out := f.call(h.UpdatePlan, http.MethodPut, "/", `{"slug":"`+f.planA.Slug+`"}`, nil, id(other.ID)); code != http.StatusConflict || errCode(out) != "DUPLICATE" {
		t.Errorf("plan slug taken = %d %v, want 409 DUPLICATE", code, out)
	}

	ent := func(feature string) string {
		code, out := f.call(h.CreateEntitlement, http.MethodPost, "/",
			`{"plan_id":"`+f.planA.ID+`","feature":"`+feature+`","value_type":"bool","value":"true"}`, nil)
		if code != http.StatusCreated {
			t.Fatalf("create entitlement %s = %d %v", feature, code, out)
		}
		return out["data"].(map[string]any)["id"].(string)
	}
	ent("one")
	two := ent("two")
	if code, out := f.call(h.UpdateEntitlement, http.MethodPut, "/", `{"feature":"one"}`, nil, id(two)); code != http.StatusConflict || errCode(out) != "DUPLICATE" {
		t.Errorf("entitlement feature taken = %d %v, want 409 DUPLICATE", code, out)
	}
	if code, out := f.call(h.CreateEntitlement, http.MethodPost, "/",
		`{"plan_id":"no-such-plan","feature":"x","value_type":"bool","value":"true"}`, nil); code != http.StatusNotFound {
		t.Errorf("entitlement on unknown plan = %d %v, want 404", code, out)
	}
	if code, _ := f.call(h.DeleteEntitlement, http.MethodDelete, "/", "", nil, id("no-such-entitlement")); code != http.StatusNotFound {
		t.Errorf("delete unknown entitlement = %d, want 404", code)
	}
	if code, out := f.call(h.CreateAddon, http.MethodPost, "/",
		`{"product_id":"no-such-product","name":"X","slug":"x-`+f.suffix+`","feature":"x","value_type":"bool","value":"true"}`, nil); code != http.StatusNotFound {
		t.Errorf("addon on unknown product = %d %v, want 404", code, out)
	}
	if code, _ := f.call(h.DeleteAddon, http.MethodDelete, "/", "", nil, id("no-such-addon")); code != http.StatusNotFound {
		t.Errorf("delete unknown addon = %d, want 404", code)
	}
	if code, _ := f.call(h.DeletePlan, http.MethodDelete, "/", "", nil, id("no-such-plan")); code != http.StatusNotFound {
		t.Errorf("delete unknown plan = %d, want 404", code)
	}
	if code, _ := f.call(h.DeleteProduct, http.MethodDelete, "/", "", nil, id("no-such-product")); code != http.StatusNotFound {
		t.Errorf("delete unknown product = %d, want 404", code)
	}
}

// A webhook subscribes only to events that are sent, for a product that
// exists.
func TestWebhookSubscriptionValidated(t *testing.T) {
	f := newAPIFixture(t)
	h := &WebhookAdminHandler{Store: f.s, Webhook: service.NewWebhookService(f.s, slog.Default(), time.Second, 1, false)}
	create := func(product, url, events string) (int, map[string]any) {
		return f.call(h.CreateWebhook, http.MethodPost, "/",
			`{"product_id":"`+product+`","url":"`+url+`","events":`+events+`}`, nil)
	}
	if code, out := create(f.prodA.ID, "https://example.com/h", `["nope.event"]`); code != http.StatusBadRequest {
		t.Errorf("unknown event = %d %v, want 400", code, out)
	}
	if code, out := create("no-such-product", "https://example.com/h", `["license.created"]`); code != http.StatusNotFound {
		t.Errorf("unknown product = %d %v, want 404", code, out)
	}
	for _, host := range []string{"2130706433", "0x7f000001", "127.1"} {
		if code, out := create(f.prodA.ID, "http://"+host+"/h", `["license.created"]`); code != http.StatusBadRequest {
			t.Errorf("numeric host %s = %d %v, want 400", host, code, out)
		}
	}
	code, out := create(f.prodA.ID, "https://0xbeef.example.com/h", `["release.published","license.updates_changed"]`)
	if code != http.StatusCreated {
		t.Fatalf("valid webhook = %d %v, want 201", code, out)
	}
	whID := out["data"].(map[string]any)["id"].(string)
	if code, out := f.call(h.UpdateWebhook, http.MethodPut, "/", `{"events":["bogus"]}`, nil, gin.Param{Key: "id", Value: whID}); code != http.StatusBadRequest {
		t.Errorf("update to unknown event = %d %v, want 400", code, out)
	}
	if code, _ := f.call(h.DeleteWebhook, http.MethodDelete, "/", "", nil, gin.Param{Key: "id", Value: whID}); code != http.StatusNoContent {
		t.Errorf("delete webhook = %d, want 204", code)
	}
	if code, _ := f.call(h.DeleteWebhook, http.MethodDelete, "/", "", nil, gin.Param{Key: "id", Value: whID}); code != http.StatusNotFound {
		t.Errorf("delete missing webhook = %d, want 404", code)
	}
	if code, _ := f.call(h.DeleteWebhook, http.MethodDelete, "/", "", nil, gin.Param{Key: "id", Value: "no-such-webhook"}); code != http.StatusNotFound {
		t.Errorf("delete unknown webhook = %d, want 404", code)
	}
}

// The SDK endpoints refuse input that used to reach the database: an
// unknown identifier_type (a 500 from the CHECK constraint), an
// identifier of only spaces (stored as "" and holding a slot) and an
// unbounded label. These checks run before the service is called.
func TestActivateInputChecks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &LicenseHandler{}
	fl := &FloatingHandler{}
	for _, tc := range []struct {
		name string
		fn   gin.HandlerFunc
		body string
	}{
		{"unknown identifier_type", h.Activate, `{"license_key":"K","identifier":"d","identifier_type":"bogus"}`},
		{"identifier_type in capitals", h.Activate, `{"license_key":"K","identifier":"d","identifier_type":"DEVICE"}`},
		{"blank identifier on activate", h.Activate, `{"license_key":"K","identifier":"   "}`},
		{"blank identifier on verify", h.Verify, `{"license_key":"K","identifier":"   "}`},
		{"blank identifier on deactivate", h.Deactivate, `{"license_key":"K","identifier":"\t"}`},
		{"label too long", h.Activate, `{"license_key":"K","identifier":"d","label":"` + strings.Repeat("x", 257) + `"}`},
		{"blank identifier on checkout", fl.CheckOut, `{"license_key":"K","identifier":"  "}`},
		{"blank identifier on heartbeat", fl.Heartbeat, `{"license_key":"K","identifier":"  "}`},
		{"blank identifier on checkin", fl.CheckIn, `{"license_key":"K","identifier":"  "}`},
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
		c.Request.Header.Set("Content-Type", "application/json")
		tc.fn(c)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400", tc.name, w.Code, w.Body.String())
		}
	}
}

// "Cancel and revoke" changes nothing when Stripe cannot confirm the
// cancel, puts an upgraded licence back on its free plan instead of
// revoking it, and revokes any other.
func TestCancelAndRevoke(t *testing.T) {
	f := newAPIFixture(t)
	setSub := func(l *model.License, sub string) {
		l.StripeSubscriptionID = sub
		l.PaymentProvider = "stripe"
		if err := f.s.UpdateLicense(f.ctx, l, "stripe_subscription_id", "payment_provider"); err != nil {
			t.Fatal(err)
		}
	}
	setSub(f.licA, "sub_cr_"+f.suffix)
	var outcome struct {
		reverted bool
		err      error
	}
	calls := 0
	h := &AdminHandler{Store: f.s, CancelSubscription: func(ctx context.Context, lic *model.License) (bool, error) {
		calls++
		return outcome.reverted, outcome.err
	}}
	status := func() string {
		l, err := f.s.FindLicenseByID(f.ctx, f.licA.ID)
		if err != nil {
			t.Fatal(err)
		}
		return l.Status
	}
	refund := func() (int, map[string]any) {
		return f.call(h.RefundLicense, http.MethodPost, "/", "", nil, gin.Param{Key: "id", Value: f.licA.ID})
	}

	outcome.err = errors.New("stripe down")
	if code, out := refund(); code != http.StatusBadGateway || status() != model.StatusActive {
		t.Fatalf("cancel failed = %d %v, status %s; want 502 and the licence untouched", code, out, status())
	}
	outcome.err, outcome.reverted = nil, true
	if code, out := refund(); code != http.StatusOK || out["data"].(map[string]any)["status"] != "reverted_to_free_plan" || status() != model.StatusActive {
		t.Fatalf("upgraded licence = %d %v, status %s; want 200 reverted_to_free_plan and not revoked", code, out, status())
	}
	outcome.reverted = false
	if code, out := refund(); code != http.StatusOK || status() != model.StatusRevoked {
		t.Fatalf("plain subscription = %d %v, status %s; want 200 and revoked", code, out, status())
	}
	if calls != 3 {
		t.Errorf("cancel hook called %d times, want 3", calls)
	}
	// Revoking twice changes nothing more.
	if code, out := refund(); code != http.StatusOK || status() != model.StatusRevoked {
		t.Fatalf("second cancel = %d %v, status %s; want 200 and still revoked", code, out, status())
	}

	// The upgrade was reverted by a subscription.deleted webhook between
	// the handler's read and the cancel, so the cancel found nothing to
	// revert. The licence is free again and must not be revoked.
	setSub(f.licB, "sub_race_"+f.suffix)
	raced := &AdminHandler{Store: f.s, CancelSubscription: func(ctx context.Context, lic *model.License) (bool, error) {
		l, err := f.s.FindLicenseByID(ctx, lic.ID)
		if err != nil {
			return false, err
		}
		l.StripeSubscriptionID, l.PaymentProvider = "", ""
		if err := f.s.UpdateLicense(ctx, l, "stripe_subscription_id", "payment_provider"); err != nil {
			return false, err
		}
		return false, nil
	}}
	code, out := f.call(raced.RefundLicense, http.MethodPost, "/", "", nil, gin.Param{Key: "id", Value: f.licB.ID})
	if l, _ := f.s.FindLicenseByID(f.ctx, f.licB.ID); code != http.StatusConflict || errCode(out) != "LICENSE_CHANGED" || l.Status != model.StatusActive {
		t.Fatalf("cancel after a concurrent revert = %d %v, status %s; want 409 LICENSE_CHANGED and still active", code, out, l.Status)
	}

	noStripe := &AdminHandler{Store: f.s}
	setSub(f.licB, "sub_cr2_"+f.suffix)
	if code, out := f.call(noStripe.RefundLicense, http.MethodPost, "/", "", nil, gin.Param{Key: "id", Value: f.licB.ID}); code != http.StatusServiceUnavailable || errCode(out) != "STRIPE_NOT_CONFIGURED" {
		t.Errorf("without Stripe = %d %v, want 503 STRIPE_NOT_CONFIGURED", code, out)
	}
}

// DeleteLicense refuses anything but a revoked/expired license with
// no payment or pending-checkout record, and records an audit line
// and a license.deleted webhook once it does delete one.
func TestDeleteLicenseRefusesAndThenDeletes(t *testing.T) {
	f := newAPIFixture(t)
	h := &AdminHandler{Store: f.s, Webhook: service.NewWebhookService(f.s, slog.Default(), time.Second, 1, true)}
	if err := f.s.CreateWebhook(f.ctx, &model.Webhook{
		ProductID: f.prodA.ID, URL: "http://127.0.0.1:9/hook", Secret: "s", Active: true,
		Events: []string{model.EventLicenseDeleted},
	}); err != nil {
		t.Fatal(err)
	}

	code, out := f.call(h.DeleteLicense, http.MethodDelete, "/", "", nil, gin.Param{Key: "id", Value: f.licA.ID})
	if code != http.StatusConflict || errCode(out) != "LICENSE_NOT_REVOKED" {
		t.Fatalf("delete an active license = %d %v, want 409 LICENSE_NOT_REVOKED", code, out)
	}

	if err := f.s.RevokeLicense(f.ctx, f.licA.ID); err != nil {
		t.Fatal(err)
	}
	f.licA.StripeCustomerID = "cus_" + f.suffix
	if err := f.s.UpdateLicense(f.ctx, f.licA, "stripe_customer_id"); err != nil {
		t.Fatal(err)
	}
	code, out = f.call(h.DeleteLicense, http.MethodDelete, "/", "", nil, gin.Param{Key: "id", Value: f.licA.ID})
	if code != http.StatusConflict || errCode(out) != "LICENSE_NOT_DELETABLE" {
		t.Fatalf("delete with a payment link = %d %v, want 409 LICENSE_NOT_DELETABLE", code, out)
	}

	f.licA.StripeCustomerID = ""
	if err := f.s.UpdateLicense(f.ctx, f.licA, "stripe_customer_id"); err != nil {
		t.Fatal(err)
	}
	code, out = f.call(h.DeleteLicense, http.MethodDelete, "/", "", nil, gin.Param{Key: "id", Value: f.licA.ID})
	if code != http.StatusNoContent {
		t.Fatalf("delete = %d %v, want 204", code, out)
	}
	if _, err := f.s.FindLicenseByID(f.ctx, f.licA.ID); err == nil {
		t.Fatal("license still found after delete")
	}
	audited := func() int {
		var n int
		if err := f.s.DB.NewRaw("SELECT count(*) FROM audit_logs WHERE entity = 'license' AND entity_id = ? AND action = 'deleted'", f.licA.ID).Scan(f.ctx, &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for i := 0; i < 50 && audited() == 0; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if n := audited(); n != 1 {
		t.Fatalf("audit lines for the delete = %d, want 1", n)
	}
	delivered := func() int {
		var n int
		if err := f.s.DB.NewRaw("SELECT count(*) FROM webhook_deliveries WHERE event = ? AND payload->'data'->>'license_id' = ?",
			model.EventLicenseDeleted, f.licA.ID).Scan(f.ctx, &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for i := 0; i < 50 && delivered() == 0; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if n := delivered(); n != 1 {
		t.Fatalf("license.deleted deliveries = %d, want 1", n)
	}

	// Already gone: a second delete is a clean 404, not an error.
	code, out = f.call(h.DeleteLicense, http.MethodDelete, "/", "", nil, gin.Param{Key: "id", Value: f.licA.ID})
	if code != http.StatusNotFound {
		t.Fatalf("second delete = %d %v, want 404", code, out)
	}
}

// Settings nothing reads are refused, and the branding values public
// /config serves must be a URL or path and a hex colour.
func TestSettingsRefuseDeadKeysAndBadBranding(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		key, val string
		ok       bool
	}{
		{"logo_url", "javascript:alert(1)", false},
		{"logo_url", "//evil.example/x.png", false},
		{"logo_url", "https://cdn.example.com/logo.png", true},
		{"logo_url", "/static/logo.png", true},
		{"logo_url", "", true},
		{"brand_color", "red;background:url(x)", false},
		{"brand_color", "#7c3aed", true},
		{"brand_color", "#abc", true},
	} {
		if got := brandingProblem(tc.key, tc.val) == ""; got != tc.ok {
			t.Errorf("%s=%q accepted %v, want %v", tc.key, tc.val, got, tc.ok)
		}
	}
	for _, key := range []string{"rate_limit_api", "rate_limit_admin", "webhook_max_attempts", "webhook_timeout", "quota_warning_threshold"} {
		if settingsWritable[key] {
			t.Errorf("%s is writable but nothing reads it", key)
		}
	}
}

// A quota keeps its meter until the caller clears it, as creating
// another type with one is refused; and a licence "moved" to the plan
// it is on changes nothing, so nothing is recorded or announced.
func TestNoOpEditsLeaveNothingBehind(t *testing.T) {
	f := newAPIFixture(t)
	h := &AdminHandler{Store: f.s, FeedURLTTL: time.Hour}
	id := func(v string) gin.Param { return gin.Param{Key: "id", Value: v} }

	code, out := f.call(h.CreateEntitlement, http.MethodPost, "/",
		`{"plan_id":"`+f.planA.ID+`","feature":"calls","value_type":"quota","value":"100","quota_period":"monthly","stripe_meter_event_name":"api_calls"}`, nil)
	if code != http.StatusCreated {
		t.Fatalf("create metered quota = %d %v", code, out)
	}
	entID := out["data"].(map[string]any)["id"].(string)
	// Still metered, a quota does not become another type: usage not yet
	// sent would go with the meter. Cleared in the same request, it does.
	if code, out := f.call(h.UpdateEntitlement, http.MethodPut, "/", `{"value_type":"bool","value":"true"}`, nil, id(entID)); code != http.StatusBadRequest {
		t.Fatalf("metered quota to bool = %d %v, want 400", code, out)
	}
	if e, err := f.s.FindEntitlementByID(f.ctx, entID); err != nil || e.ValueType != "quota" || e.StripeMeterEventName != "api_calls" {
		t.Fatalf("refused change left %+v, %v; want the metered quota", e, err)
	}
	if code, out := f.call(h.UpdateEntitlement, http.MethodPut, "/", `{"value_type":"bool","value":"true","stripe_meter_event_name":""}`, nil, id(entID)); code != http.StatusOK {
		t.Fatalf("quota to bool with the meter cleared = %d %v", code, out)
	}
	if e, err := f.s.FindEntitlementByID(f.ctx, entID); err != nil || e.ValueType != "bool" || e.StripeMeterEventName != "" {
		t.Fatalf("bool entitlement = %+v, %v; want no meter", e, err)
	}

	// The plan retyped since the licence was issued: the licence keeps
	// the update period it has, as nothing is written.
	if _, err := f.s.DB.NewRaw("UPDATE products SET feed_license_required = true WHERE id = ?", f.prodA.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB.NewRaw("UPDATE licenses SET updates_until = now() + interval '30 days' WHERE id = ?", f.licA.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB.NewRaw("UPDATE plans SET license_type = 'subscription' WHERE id = ?", f.licA.PlanID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	if code, out := f.call(h.ChangeLicensePlan, http.MethodPost, "/", `{"plan_id":"`+f.licA.PlanID+`"}`, nil, id(f.licA.ID)); code != http.StatusOK {
		t.Fatalf("change to the current plan = %d %v, want 200", code, out)
	}
	if got, err := f.s.FindLicenseByID(f.ctx, f.licA.ID); err != nil || got.UpdatesUntil == nil {
		t.Fatalf("licence after a change to its own plan = %+v, %v; want its update period kept", got, err)
	}
	time.Sleep(300 * time.Millisecond) // audit lines are written in the background
	var n int
	if err := f.s.DB.NewRaw("SELECT count(*) FROM audit_logs WHERE entity_id = ? AND action = 'plan_changed'", f.licA.ID).Scan(f.ctx, &n); err != nil || n != 0 {
		t.Fatalf("plan_changed audit lines for a change to the current plan = %d, %v; want 0", n, err)
	}
}

// An addon taken off sale (active=false) is attached to no further
// licence, nor enabled again where its attachment was switched off;
// the licences that have it keep it.
func TestInactiveAddonKeepsItsLicences(t *testing.T) {
	f := newAPIFixture(t)
	h := &AdminHandler{Store: f.s}
	addon := &model.Addon{ProductID: f.prodA.ID, Name: "Retired", Slug: "retired-" + f.suffix, Feature: "retired",
		ValueType: "bool", Value: "true", Active: true}
	if err := f.s.CreateAddon(f.ctx, addon); err != nil {
		t.Fatal(err)
	}
	other := &model.License{ProductID: f.prodA.ID, PlanID: f.planA.ID, Email: "other-addon-" + f.suffix + "@example.com",
		LicenseKey: "KG-ADDON-OTHER-" + f.suffix, Status: model.StatusActive}
	switched := &model.License{ProductID: f.prodA.ID, PlanID: f.planA.ID, Email: "switched-addon-" + f.suffix + "@example.com",
		LicenseKey: "KG-ADDON-SWITCHED-" + f.suffix, Status: model.StatusActive}
	for _, l := range []*model.License{other, switched} {
		if err := f.s.CreateLicense(f.ctx, l); err != nil {
			t.Fatal(err)
		}
	}
	post := func(licID string) (int, map[string]any) {
		return f.call(h.AddLicenseAddon, http.MethodPost, "/", `{"addon_id":"`+addon.ID+`"}`, nil, gin.Param{Key: "id", Value: licID})
	}
	for _, l := range []*model.License{f.licA, switched} {
		if code, out := post(l.ID); code != http.StatusCreated {
			t.Fatalf("attach while offered = %d %v", code, out)
		}
	}
	if _, err := f.s.DB.NewRaw("UPDATE license_addons SET enabled = false WHERE license_id = ?", switched.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB.NewRaw("UPDATE addons SET active = false WHERE id = ?", addon.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}

	if code, out := post(other.ID); code != http.StatusConflict || errCode(out) != "ADDON_INACTIVE" {
		t.Errorf("attach once off sale = %d %v, want 409 ADDON_INACTIVE", code, out)
	}
	if code, out := post(switched.ID); code != http.StatusConflict || errCode(out) != "ADDON_INACTIVE" {
		t.Errorf("enable again once off sale = %d %v, want 409 ADDON_INACTIVE", code, out)
	}
	if code, out := post(f.licA.ID); code != http.StatusOK {
		t.Errorf("asking again for a licence that has it = %d %v, want 200", code, out)
	}
	for lic, want := range map[*model.License]int{f.licA: 1, switched: 0, other: 0} {
		addons, _, err := f.s.ListLicenseAddons(f.ctx, lic.ID, store.All)
		if err != nil || len(addons) != want {
			t.Errorf("enabled attachments of %s = %d (%v), want %d", lic.Email, len(addons), err, want)
		}
	}
}

// Reinstating lifts a suspension and nothing else. A licence whose
// expiry and grace ran out meanwhile still does not work, and the
// answer says so and what brings it back, rather than reading "active"
// alone.
func TestReinstateSaysWhenTheLicenceLapsedMeanwhile(t *testing.T) {
	f := newAPIFixture(t)
	h := &AdminHandler{Store: f.s}
	reinstate := func(lic *model.License, validUntil string) map[string]any {
		t.Helper()
		if _, err := f.s.DB.NewRaw("UPDATE licenses SET status = 'suspended', valid_until = "+validUntil+" WHERE id = ?", lic.ID).Exec(f.ctx); err != nil {
			t.Fatal(err)
		}
		code, out := f.call(h.ReinstateLicense, http.MethodPost, "/", "", nil, gin.Param{Key: "id", Value: lic.ID})
		if code != http.StatusOK {
			t.Fatalf("reinstate = %d %v", code, out)
		}
		return out["data"].(map[string]any)
	}
	if d := reinstate(f.licA, "now() - interval '60 days'"); d["usable"] != false || d["notice"] == nil {
		t.Errorf("reinstating a licence that lapsed while suspended = %v, want usable false with a notice", d)
	}
	if d := reinstate(f.licB, "now() + interval '30 days'"); d["usable"] != true || d["notice"] != nil {
		t.Errorf("reinstating a licence within its term = %v, want usable true", d)
	}
}

// A licence on a Stripe subscription is reinstated only once Stripe has
// been read, and answers as the subscription leaves it: a Stripe that
// cannot answer leaves it suspended, and one Stripe paused meanwhile
// says so.
func TestReinstateOfAStripeLicenceFollowsStripe(t *testing.T) {
	f := newAPIFixture(t)
	if _, err := f.s.DB.NewRaw("UPDATE licenses SET status = 'suspended', suspended_by = 'admin', suspended_at = now(), stripe_subscription_id = 'sub_follow_' || id WHERE id = ?", f.licA.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	h := &AdminHandler{Store: f.s}
	reinstate := func() (int, map[string]any) {
		t.Helper()
		return f.call(h.ReinstateLicense, http.MethodPost, "/", "", nil, gin.Param{Key: "id", Value: f.licA.ID})
	}
	status := func() string {
		t.Helper()
		var st string
		if err := f.s.DB.NewRaw("SELECT status FROM licenses WHERE id = ?", f.licA.ID).Scan(f.ctx, &st); err != nil {
			t.Fatal(err)
		}
		return st
	}

	// One that does not exist is a 404, not taken for a failed read.
	if code, out := f.call(h.ReinstateLicense, http.MethodPost, "/", "", nil, gin.Param{Key: "id", Value: "no-such-license"}); code != http.StatusNotFound {
		t.Fatalf("reinstate of a licence that does not exist = %d %v, want 404", code, out)
	}

	h.FollowSubscription = func(context.Context, *model.License) (func(context.Context) error, error) {
		return nil, errors.New("stripe unreachable")
	}
	if code, out := reinstate(); code != http.StatusBadGateway || errCode(out) != "STRIPE_UNAVAILABLE" || status() != model.StatusSuspended {
		t.Fatalf("Stripe unreachable: %d %v, licence %s; want 502 STRIPE_UNAVAILABLE and still suspended", code, out, status())
	}
	h.FollowSubscription = func(context.Context, *model.License) (func(context.Context) error, error) {
		return nil, apperr.New(http.StatusConflict, "STRIPE_NOT_VISIBLE", "not visible")
	}
	if code, out := reinstate(); code != http.StatusConflict || errCode(out) != "STRIPE_NOT_VISIBLE" || status() != model.StatusSuspended {
		t.Fatalf("subscription not visible: %d %v, licence %s; want 409 STRIPE_NOT_VISIBLE and still suspended", code, out, status())
	}

	// Paused in Stripe meanwhile: what the follow writes is the answer.
	h.FollowSubscription = func(_ context.Context, lic *model.License) (func(context.Context) error, error) {
		return func(ctx context.Context) error {
			_, err := f.s.DB.NewRaw("UPDATE licenses SET status = 'suspended', suspended_by = 'stripe', suspended_at = now() WHERE id = ?", lic.ID).Exec(ctx)
			return err
		}, nil
	}
	code, out := reinstate()
	if code != http.StatusOK {
		t.Fatalf("reinstate = %d %v", code, out)
	}
	d := out["data"].(map[string]any)
	if d["status"] != model.StatusSuspended || d["usable"] != false || !strings.Contains(fmt.Sprint(d["notice"]), "paused") {
		t.Fatalf("paused in Stripe meanwhile: %v, want suspended, not usable, and a notice saying it is paused", d)
	}

	// Ended with its subscription: no expiry date can be set on it here,
	// so the answer does not offer one.
	if _, err := f.s.DB.NewRaw("UPDATE licenses SET status = 'canceled', suspended_by = NULL, suspended_at = NULL, canceled_at = now(), valid_until = now() - interval '1 hour' WHERE id = ?", f.licA.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	code, out = reinstate()
	e, _ := out["error"].(map[string]any)
	if code != http.StatusConflict || errCode(out) != "EXPIRY_PASSED" || !strings.Contains(fmt.Sprint(e["message"]), "unlink") {
		t.Fatalf("ended with its subscription: %d %v, want 409 EXPIRY_PASSED saying to unlink", code, out)
	}
}

// The seats a licence holds travel with it in both export formats.
func TestExportCarriesQuantity(t *testing.T) {
	f := newAPIFixture(t)
	h := &AdminHandler{Store: f.s}
	if _, err := f.s.DB.NewRaw("UPDATE licenses SET quantity = 7 WHERE id = ?", f.licA.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	export := func(format string) string {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/admin/licenses/export?format="+format+"&product_id="+f.prodA.ID, nil)
		h.ExportLicenses(c)
		if w.Code != http.StatusOK {
			t.Fatalf("%s export = %d: %s", format, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(export("json")), &rows); err != nil || len(rows) == 0 || rows[0]["quantity"] != float64(7) {
		t.Fatalf("json export = %v, %v; want quantity 7", rows, err)
	}
	lines := strings.Split(strings.TrimSpace(export("csv")), "\n")
	if !strings.HasSuffix(lines[0], ",quantity") || len(lines) < 2 || !strings.HasSuffix(strings.TrimSpace(lines[1]), ",7") {
		t.Fatalf("csv export = %q, want a quantity column last holding 7", lines)
	}
}
