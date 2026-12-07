package service

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"log/slog"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
)

func TestWebhookEventRegistered_ActivationIPChanged(t *testing.T) {
	if !model.IsValidWebhookEvent(model.EventLicenseActivationIPChanged) {
		t.Fatalf("%q is not accepted by IsValidWebhookEvent", model.EventLicenseActivationIPChanged)
	}
	if !slices.Contains(model.WebhookEvents, model.EventLicenseActivationIPChanged) {
		t.Fatalf("%q missing from model.WebhookEvents", model.EventLicenseActivationIPChanged)
	}
}

func setupVerifyIPService(t *testing.T) (*store.Store, *LicenseService, *model.Product, *model.License, *bodyReceiver) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("skipping integration test: TEST_DATABASE_URL not set")
	}
	s, err := store.New(dsn)
	if err != nil {
		t.Skipf("skipping integration test: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.RunMigrations("../../db/migrations"); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	ctx := context.Background()
	suffix := time.Now().Format("150405.000000")
	prod := &model.Product{Name: "IP Verify " + suffix, Slug: "ip-verify-" + suffix, Type: "desktop"}
	if err := s.CreateProduct(ctx, prod); err != nil {
		t.Fatalf("create product: %v", err)
	}
	plan := &model.Plan{
		ProductID: prod.ID, Name: "Single", Slug: "single-" + suffix,
		LicenseType: "perpetual", LicenseModel: "standard", MaxActivations: 1,
	}
	if err := s.CreatePlan(ctx, plan); err != nil {
		t.Fatalf("create plan: %v", err)
	}
	lic := &model.License{
		ProductID: prod.ID, PlanID: plan.ID,
		Email:      "ip-verify-" + suffix + "@example.com",
		LicenseKey: "KG-IP-" + suffix,
		Status:     model.StatusActive,
	}
	if err := s.CreateLicense(ctx, lic); err != nil {
		t.Fatalf("create license: %v", err)
	}

	recv := newBodyReceiver(t)
	wh := &model.Webhook{
		ProductID: prod.ID,
		URL:       recv.srv.URL,
		Secret:    "whsec_test",
		Events:    []string{model.EventLicenseActivationIPChanged},
		Active:    true,
	}
	if err := s.CreateWebhook(ctx, wh); err != nil {
		t.Fatalf("create webhook: %v", err)
	}

	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	whSvc := NewWebhookService(s, slog.Default(), 5*time.Second, 1, true)
	licSvc := NewLicenseService(s, priv, slog.Default(), nil, whSvc)
	return s, licSvc, prod, lic, recv
}

func TestVerifyTracksIPAndEmitsWebhookOnChange(t *testing.T) {
	s, ls, _, lic, recv := setupVerifyIPService(t)
	ctx := context.Background()

	// 1. Activate on machine A (198.51.100.10).
	if _, err := ls.Activate(ctx, ActivateInput{
		LicenseKey:     lic.LicenseKey,
		Identifier:     "cloned-box",
		IdentifierType: "device",
		IPAddress:      "198.51.100.10",
	}); err != nil {
		t.Fatalf("activate: %v", err)
	}
	act, err := s.FindActivation(ctx, lic.ID, "cloned-box")
	if err != nil {
		t.Fatalf("find activation: %v", err)
	}
	if act.IPAddress != "198.51.100.10" || act.LastVerifiedIP != "198.51.100.10" {
		t.Fatalf("initial activation IPs = (ip:%q, last_verified:%q), want both 198.51.100.10",
			act.IPAddress, act.LastVerifiedIP)
	}

	// 2. Verify from same IP: succeeds, no webhook.
	if _, err := ls.Verify(ctx, VerifyInput{
		LicenseKey: lic.LicenseKey,
		Identifier: "cloned-box",
		IPAddress:  "198.51.100.10",
	}); err != nil {
		t.Fatalf("same-IP verify: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	recv.mu.Lock()
	if len(recv.bodies) != 0 {
		t.Fatalf("same-IP verify emitted %d webhooks, want 0", len(recv.bodies))
	}
	recv.mu.Unlock()

	// 3. Verify from cloned machine B (203.0.113.42): succeeds (not blocked) and emits 1 webhook.
	if _, err := ls.Verify(ctx, VerifyInput{
		LicenseKey: lic.LicenseKey,
		Identifier: "cloned-box",
		IPAddress:  "203.0.113.42",
	}); err != nil {
		t.Fatalf("new-IP verify: %v", err)
	}
	bodies, _ := recv.wait(t, 1)
	if len(bodies) != 1 {
		t.Fatalf("got %d webhooks, want 1", len(bodies))
	}
	if bodies[0]["event"] != model.EventLicenseActivationIPChanged {
		t.Errorf("event = %v, want %s", bodies[0]["event"], model.EventLicenseActivationIPChanged)
	}
	data, _ := bodies[0]["data"].(map[string]any)
	if data["activation_id"] != act.ID || data["license_id"] != lic.ID ||
		data["identifier"] != "cloned-box" ||
		data["previous_ip"] != "198.51.100.10" || data["new_ip"] != "203.0.113.42" {
		t.Errorf("unexpected webhook data: %#v", data)
	}

	// 4. Repeat verify from 203.0.113.42: no duplicate webhook.
	if _, err := ls.Verify(ctx, VerifyInput{
		LicenseKey: lic.LicenseKey,
		Identifier: "cloned-box",
		IPAddress:  "203.0.113.42",
	}); err != nil {
		t.Fatalf("repeat new-IP verify: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	recv.mu.Lock()
	if len(recv.bodies) != 1 {
		t.Fatalf("repeat new-IP emitted extra webhook (total %d, want 1)", len(recv.bodies))
	}
	recv.mu.Unlock()

	// 5. Subsequent IP transition (203.0.113.42 -> 198.51.100.99): emits 2nd webhook.
	if _, err := ls.Verify(ctx, VerifyInput{
		LicenseKey: lic.LicenseKey,
		Identifier: "cloned-box",
		IPAddress:  "198.51.100.99",
	}); err != nil {
		t.Fatalf("second IP change verify: %v", err)
	}
	bodies, _ = recv.wait(t, 2)
	data2, _ := bodies[1]["data"].(map[string]any)
	if data2["previous_ip"] != "203.0.113.42" || data2["new_ip"] != "198.51.100.99" {
		t.Errorf("second transition data = %#v, want 203.0.113.42 -> 198.51.100.99", data2)
	}

	// 6. Empty IP verify: does not overwrite last_verified_ip or emit webhook.
	if _, err := ls.Verify(ctx, VerifyInput{
		LicenseKey: lic.LicenseKey,
		Identifier: "cloned-box",
		IPAddress:  "",
	}); err != nil {
		t.Fatalf("empty-IP verify: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	recv.mu.Lock()
	if len(recv.bodies) != 2 {
		t.Fatalf("empty-IP verify emitted extra webhook (total %d, want 2)", len(recv.bodies))
	}
	recv.mu.Unlock()
	act, err = s.FindActivation(ctx, lic.ID, "cloned-box")
	if err != nil {
		t.Fatalf("reload activation: %v", err)
	}
	if act.LastVerifiedIP != "198.51.100.99" {
		t.Errorf("last_verified_ip = %q, want 198.51.100.99", act.LastVerifiedIP)
	}

	// 7. Existing repeat Activate behavior is unaffected (already_activated, no ip_changed webhook).
	res, err := ls.Activate(ctx, ActivateInput{
		LicenseKey:     lic.LicenseKey,
		Identifier:     "cloned-box",
		IdentifierType: "device",
		IPAddress:      "198.51.100.10",
	})
	if err != nil {
		t.Fatalf("repeat activate: %v", err)
	}
	if res.Status != "already_activated" {
		t.Errorf("repeat activate status = %q, want already_activated", res.Status)
	}
	time.Sleep(100 * time.Millisecond)
	recv.mu.Lock()
	if len(recv.bodies) != 2 {
		t.Fatalf("repeat activate emitted ip_changed webhook (total %d, want 2)", len(recv.bodies))
	}
	recv.mu.Unlock()
}

func TestVerifyConcurrentSameNewIPSingleWebhook(t *testing.T) {
	s, ls, _, lic, recv := setupVerifyIPService(t)
	ctx := context.Background()

	if _, err := ls.Activate(ctx, ActivateInput{
		LicenseKey:     lic.LicenseKey,
		Identifier:     "race-box",
		IdentifierType: "device",
		IPAddress:      "198.51.100.10",
	}); err != nil {
		t.Fatalf("activate: %v", err)
	}

	const workers = 8
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := ls.Verify(ctx, VerifyInput{
				LicenseKey: lic.LicenseKey,
				Identifier: "race-box",
				IPAddress:  "203.0.113.77",
			})
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent verify: %v", err)
		}
	}

	bodies, _ := recv.wait(t, 1)
	time.Sleep(150 * time.Millisecond)
	recv.mu.Lock()
	total := len(recv.bodies)
	recv.mu.Unlock()
	if total != 1 || len(bodies) != 1 {
		t.Fatalf("concurrent verify from same new IP emitted %d webhooks, want 1", total)
	}

	var deliveryCount int
	if err := s.DB.NewRaw(
		"SELECT count(*) FROM webhook_deliveries wd JOIN webhooks w ON w.id = wd.webhook_id WHERE w.product_id = ? AND wd.event = ?",
		lic.ProductID, model.EventLicenseActivationIPChanged,
	).Scan(ctx, &deliveryCount); err != nil {
		t.Fatalf("count deliveries: %v", err)
	}
	if deliveryCount != 1 {
		t.Errorf("webhook_deliveries count = %d, want 1", deliveryCount)
	}
}

