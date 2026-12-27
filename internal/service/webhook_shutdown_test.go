package service

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tabloy/keygate/internal/store"
)

func TestWebhookShutdownWaitsForAcceptedDelivery(t *testing.T) {
	f := newRetryFixture(t, http.StatusOK)
	started := make(chan struct{})
	release := make(chan struct{})
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(receiver.Close)
	f.wh.URL = receiver.URL
	if err := f.s.UpdateWebhook(f.ctx, f.wh, "url"); err != nil {
		t.Fatal(err)
	}

	svc := NewWebhookService(f.s, slog.Default(), 2*time.Second, 5, true)
	if err := svc.DispatchWithLog(f.ctx, f.wh.ProductID, "license.created", map[string]any{"license_id": "lic_shutdown"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("delivery did not start")
	}

	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() { done <- svc.Shutdown(ctx) }()
	select {
	case err := <-done:
		t.Fatalf("shutdown returned before delivery finished: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

func TestWebhookShutdownReleasesRejectedWork(t *testing.T) {
	f := newRetryFixture(t, http.StatusOK)
	svc := NewWebhookService(f.s, slog.Default(), 2*time.Second, 5, true)
	if err := svc.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	assertReleased := func(id string) {
		t.Helper()
		d := f.load(id)
		if d.ClaimToken != "" {
			t.Fatalf("delivery %s remains claimed by %q", id, d.ClaimToken)
		}
		if d.NextRetry == nil || d.NextRetry.After(time.Now().Add(time.Second)) {
			t.Fatalf("delivery %s is not immediately retryable: %v", id, d.NextRetry)
		}
	}

	if err := svc.DispatchWithLog(f.ctx, f.wh.ProductID, "license.created", map[string]any{"license_id": "lic_rejected"}); err != nil {
		t.Fatal(err)
	}
	deliveries, _, err := f.s.ListWebhookDeliveries(f.ctx, store.WebhookDeliveryFilter{WebhookID: f.wh.ID, Limit: 20})
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("initial deliveries = %d, %v; want 1", len(deliveries), err)
	}
	assertReleased(deliveries[0].ID)

	if _, err := svc.Redispatch(f.ctx, deliveries[0].ID); err != nil {
		t.Fatal(err)
	}
	deliveries, _, err = f.s.ListWebhookDeliveries(f.ctx, store.WebhookDeliveryFilter{WebhookID: f.wh.ID, Limit: 20})
	if err != nil || len(deliveries) != 2 {
		t.Fatalf("after redispatch deliveries = %d, %v; want 2", len(deliveries), err)
	}
	assertReleased(deliveries[0].ID)
	assertReleased(deliveries[1].ID)

	retry := f.due()
	svc.ProcessRetries(f.ctx)
	assertReleased(retry.ID)
}
