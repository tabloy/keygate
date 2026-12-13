package service

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

type headerReceiver struct {
	mu      sync.Mutex
	headers []http.Header
	bodies  [][]byte
	srv     *httptest.Server
}

func newHeaderReceiver(t *testing.T) *headerReceiver {
	t.Helper()
	r := &headerReceiver{}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body := make([]byte, req.ContentLength)
		_, _ = req.Body.Read(body)
		r.mu.Lock()
		r.headers = append(r.headers, req.Header.Clone())
		r.bodies = append(r.bodies, body)
		r.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *headerReceiver) wait(t *testing.T, n int) ([]http.Header, [][]byte) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		got := len(r.headers)
		if got >= n {
			h, b := append([]http.Header(nil), r.headers...), append([][]byte(nil), r.bodies...)
			r.mu.Unlock()
			return h, b
		}
		r.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("%d deliveries arrived, want %d", got, n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A real delivery carries both the legacy, un-timestamped signature
// (so receivers already verifying it in production see no change) and
// a new timestamped one a receiver can use to reject a replayed
// delivery -- the old header alone never goes stale, so a captured
// request with a valid old signature can otherwise be replayed forever.
func TestWebhookDeliveryCarriesTimestampedSignature(t *testing.T) {
	f := newRetryFixture(t, http.StatusOK)
	rcv := newHeaderReceiver(t)
	f.wh.URL = rcv.srv.URL
	if err := f.s.UpdateWebhook(f.ctx, f.wh, "url"); err != nil {
		t.Fatal(err)
	}

	svc := NewWebhookService(f.s, slog.Default(), 2*time.Second, 5, true)
	if err := svc.DispatchWithLog(f.ctx, f.wh.ProductID, "license.created", map[string]any{"license_id": "lic_1"}); err != nil {
		t.Fatal(err)
	}
	headers, bodies := rcv.wait(t, 1)
	h, body := headers[0], bodies[0]

	legacy := h.Get("X-Keygate-Signature")
	if legacy == "" || legacy[:7] != "sha256=" {
		t.Fatalf("legacy signature missing or reformatted: %q", legacy)
	}
	wantLegacy := "sha256=" + signPayload(body, f.wh.Secret)
	if legacy != wantLegacy {
		t.Fatalf("legacy signature = %q, want %q (must not change: live receivers verify it)", legacy, wantLegacy)
	}

	tsHeader := h.Get("X-Keygate-Timestamp")
	if tsHeader == "" {
		t.Fatal("missing X-Keygate-Timestamp")
	}
	ts, err := strconv.ParseInt(tsHeader, 10, 64)
	if err != nil {
		t.Fatalf("X-Keygate-Timestamp not an integer: %q", tsHeader)
	}
	if skew := time.Since(time.Unix(ts, 0)); skew < 0 || skew > 10*time.Second {
		t.Fatalf("X-Keygate-Timestamp skew = %v, want near now", skew)
	}

	v2 := h.Get("X-Keygate-Signature-V2")
	wantV2 := "sha256=" + signTimestampedPayload(ts, body, f.wh.Secret)
	if v2 != wantV2 {
		t.Fatalf("X-Keygate-Signature-V2 = %q, want %q", v2, wantV2)
	}

	// Replaying the same body under a different (fresh) timestamp must
	// produce a different V2 signature -- otherwise the timestamp is
	// decorative and buys no actual replay protection.
	otherV2 := signTimestampedPayload(ts+3600, body, f.wh.Secret)
	if v2 == "sha256="+otherV2 {
		t.Fatal("V2 signature does not depend on the timestamp")
	}
}
