package service

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
)

type bodyReceiver struct {
	mu     sync.Mutex
	bodies []map[string]any
	ids    []string // X-Keygate-Delivery, in arrival order
	srv    *httptest.Server
}

func newBodyReceiver(t *testing.T) *bodyReceiver {
	t.Helper()
	r := &bodyReceiver{}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		r.mu.Lock()
		r.bodies = append(r.bodies, body)
		r.ids = append(r.ids, req.Header.Get("X-Keygate-Delivery"))
		r.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *bodyReceiver) wait(t *testing.T, n int) ([]map[string]any, []string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		got := len(r.bodies)
		if got >= n {
			b, ids := append([]map[string]any(nil), r.bodies...), append([]string(nil), r.ids...)
			r.mu.Unlock()
			return b, ids
		}
		r.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("%d deliveries arrived, want %d", got, n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Every delivery of one event carries the same body id: to each of the
// product's endpoints, and again in a manual resend, which gets a new
// X-Keygate-Delivery. A receiver deduping on the id sees a resend of
// something it processed as the same event.
func TestWebhookEventIDStableAcrossEndpointsAndResend(t *testing.T) {
	f := newRetryFixture(t, http.StatusOK)
	rcv := newBodyReceiver(t)
	f.wh.URL = rcv.srv.URL
	if err := f.s.UpdateWebhook(f.ctx, f.wh, "url"); err != nil {
		t.Fatal(err)
	}
	second := &model.Webhook{ProductID: f.wh.ProductID, URL: rcv.srv.URL + "/second", Secret: "s2",
		Events: []string{"license.created"}, Active: true}
	if err := f.s.CreateWebhook(f.ctx, second); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.s.DB.NewRaw("DELETE FROM webhook_deliveries WHERE webhook_id = ?", second.ID).Exec(f.ctx)
	})

	svc := NewWebhookService(f.s, slog.Default(), 2*time.Second, 5, true)
	if err := svc.DispatchWithLog(f.ctx, f.wh.ProductID, "license.created", map[string]any{"license_id": "lic_1"}); err != nil {
		t.Fatal(err)
	}
	bodies, _ := rcv.wait(t, 2)
	id, _ := bodies[0]["id"].(string)
	if id == "" {
		t.Fatalf("payload has no id: %v", bodies[0])
	}
	if other, _ := bodies[1]["id"].(string); other != id {
		t.Fatalf("the two endpoints got ids %q and %q, want one event id", id, other)
	}

	deliveries, _, err := f.s.ListWebhookDeliveries(f.ctx, store.WebhookDeliveryFilter{WebhookID: f.wh.ID, Limit: 10})
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("deliveries = %d, %v; want 1", len(deliveries), err)
	}
	if _, err := svc.Redispatch(f.ctx, deliveries[0].ID); err != nil {
		t.Fatalf("Redispatch: %v", err)
	}
	bodies, ids := rcv.wait(t, 3)
	if resent, _ := bodies[2]["id"].(string); resent != id {
		t.Fatalf("resend carried id %q, want the event's %q", resent, id)
	}
	if ids[2] == ids[0] || ids[2] == ids[1] {
		t.Fatal("a resend should get its own X-Keygate-Delivery")
	}
}

// The test delivery is shaped like a real event, id included.
func TestWebhookTestDeliveryHasID(t *testing.T) {
	f := newRetryFixture(t, http.StatusOK)
	rcv := newBodyReceiver(t)
	f.wh.URL = rcv.srv.URL
	if err := f.s.UpdateWebhook(f.ctx, f.wh, "url"); err != nil {
		t.Fatal(err)
	}
	svc := NewWebhookService(f.s, slog.Default(), 2*time.Second, 5, true)
	if _, err := svc.DeliverTest(f.ctx, f.wh); err != nil {
		t.Fatal(err)
	}
	bodies, _ := rcv.wait(t, 1)
	if id, _ := bodies[0]["id"].(string); id == "" {
		t.Fatalf("test payload has no id: %v", bodies[0])
	}
}
