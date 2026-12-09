package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	stripe "github.com/stripe/stripe-go/v82"
	"github.com/uptrace/bun"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
)

// meteredTestSetup wires a real store + a recordable fake Stripe
// dispatcher. Skips the test cleanly when TEST_DATABASE_URL isn't
// set, matching the pattern used by store integration tests.
type meteredTestSetup struct {
	store    *store.Store
	syncer   *MeteredBillingSyncer
	captured []stripeMeterEvent
	mu       sync.Mutex
	failNext error
	waits    []time.Duration // what the syncer waited, not sleeping
}

func (m *meteredTestSetup) dispatch(_ context.Context, in stripeMeterEvent) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failNext != nil {
		err := m.failNext
		m.failNext = nil
		return "", err
	}
	m.captured = append(m.captured, in)
	return "evt_" + in.Identifier, nil
}

// makeDue lets every waiting row be sent now, as if its wait were over.
func (m *meteredTestSetup) makeDue(t *testing.T, ctx context.Context) {
	t.Helper()
	if _, err := m.store.DB.NewRaw("UPDATE metered_events SET next_attempt_at = NULL WHERE synced = false").Exec(ctx); err != nil {
		t.Fatal(err)
	}
}

// queue enqueues usage as RecordUsage does: billed to the entitlement's
// meter and the license's Stripe customer as they are at this moment.
func (m *meteredTestSetup) queue(ctx context.Context, lic *model.License, ent *model.Entitlement, periodKey string, quantity int64) error {
	return m.store.InsertMeteredEvent(ctx, lic.ID, ent.Feature, periodKey, ent.StripeMeterEventName, lic.StripeCustomerID, quantity)
}

func setupMeteredTest(t *testing.T) (*meteredTestSetup, context.Context) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("skipping integration test: TEST_DATABASE_URL not set")
	}
	s, err := store.New(dsn)
	if err != nil {
		t.Skipf("skipping integration test: %v", err)
	}
	if err := s.RunMigrations("../../db/migrations"); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	// These tests assert exact push counts against a fake Stripe, so
	// the queue must start empty. Rows left behind by e2e runs (the
	// dev server pushes to real Stripe test mode and gets killed
	// mid-queue) would otherwise be pushed too. TEST_DATABASE_URL is a
	// disposable database by contract.
	if _, err := s.DB.NewRaw("DELETE FROM metered_events WHERE synced = false").Exec(context.Background()); err != nil {
		t.Fatalf("clear metered queue: %v", err)
	}

	return newMeteredTestSetup(s), context.Background()
}

func newMeteredTestSetup(s *store.Store) *meteredTestSetup {
	setup := &meteredTestSetup{store: s}
	setup.syncer = &MeteredBillingSyncer{
		store:       s,
		logger:      slog.Default(),
		dispatch:    setup.dispatch,
		maxAttempts: 3,
		wait: func(_ context.Context, d time.Duration) bool {
			setup.waits = append(setup.waits, d)
			return true
		},
	}
	return setup
}

// scratchMeteredTest is setupMeteredTest on a migrated database of its
// own, dropped after: for a test that takes the schema down and up, which
// left half done would break every later run on the shared one.
func scratchMeteredTest(t *testing.T) (*meteredTestSetup, context.Context) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("skipping integration test: TEST_DATABASE_URL not set")
	}
	admin, err := store.New(dsn)
	if err != nil {
		t.Skipf("skipping integration test: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	ctx := context.Background()
	name := fmt.Sprintf("keygate_metered_scratch_%d", time.Now().UnixNano())
	if _, err := admin.DB.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Skipf("cannot create a scratch database: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.DB.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	s, err := store.New(u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.RunMigrations("../../db/migrations"); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	return newMeteredTestSetup(s), ctx
}

// seedMeteredLicense creates a product → plan → entitlement (with a
// stripe_meter_event_name) → license tied to a stripe_customer_id.
// Returns the license + entitlement event_name for use in
// dispatcher-shape assertions.
func seedMeteredLicense(t *testing.T, s *store.Store, ctx context.Context, eventName, stripeCustomerID string) (*model.License, *model.Entitlement) {
	t.Helper()
	suffix := time.Now().Format("150405.000") + "-" + strconv.Itoa(int(time.Now().UnixNano()%1000000))
	prod := &model.Product{Name: "Metered " + suffix, Slug: "metered-" + suffix, Type: "hybrid"}
	if err := s.CreateProduct(ctx, prod); err != nil {
		t.Fatalf("product: %v", err)
	}
	plan := &model.Plan{
		ProductID: prod.ID, Name: "Pro", Slug: "pro-" + suffix,
		LicenseType: "subscription", LicenseModel: "standard",
		GraceDays: 7, MaxActivations: 5,
	}
	if err := s.CreatePlan(ctx, plan); err != nil {
		t.Fatalf("plan: %v", err)
	}
	ent := &model.Entitlement{
		PlanID: plan.ID, Feature: "api_calls",
		ValueType: "quota", Value: "1000", QuotaPeriod: "monthly",
		StripeMeterEventName: eventName,
	}
	if err := s.CreateEntitlement(ctx, ent); err != nil {
		t.Fatalf("entitlement: %v", err)
	}
	lic := &model.License{
		ProductID: prod.ID, PlanID: plan.ID,
		Email:            "metered-" + suffix + "@example.com",
		LicenseKey:       "KEY-metered-" + suffix,
		Status:           model.StatusActive,
		StripeCustomerID: stripeCustomerID,
	}
	if err := s.CreateLicense(ctx, lic); err != nil {
		t.Fatalf("license: %v", err)
	}
	return lic, ent
}

// Happy path: a single enqueued event pushes once, marks synced,
// captures the external id.
func TestMeteredSync_HappyPath(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "api_calls_meter", "cus_TEST_123")

	if err := tt.queue(ctx, lic, ent, "2026-05", 7); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	pushed := tt.syncer.RunOnce(ctx, 10)
	if pushed != 1 {
		t.Fatalf("expected 1 push, got %d", pushed)
	}
	if len(tt.captured) != 1 {
		t.Fatalf("dispatcher should have seen one event, got %d", len(tt.captured))
	}
	ev := tt.captured[0]
	if ev.EventName != "api_calls_meter" || ev.CustomerID != "cus_TEST_123" || ev.Quantity != 7 {
		t.Fatalf("dispatcher payload off: %+v", ev)
	}
	if ev.Identifier == "" {
		t.Fatal("identifier must be non-empty for Stripe dedup")
	}

	// Row marked synced + external_id set.
	rows, _ := tt.store.ListMeteredBilling(ctx, lic.ID)
	if len(rows) != 1 || !rows[0].Synced {
		t.Fatalf("row should be synced: %+v", rows)
	}
	if rows[0].ExternalID == "" {
		t.Fatal("external_id should be recorded")
	}
}

// Re-running drains nothing (no unsynced rows).
func TestMeteredSync_Idempotent(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev", "cus_idem")
	_ = tt.queue(ctx, lic, ent, "2026-05", 1)
	tt.syncer.RunOnce(ctx, 10)
	tt.syncer.RunOnce(ctx, 10) // second call
	if len(tt.captured) != 1 {
		t.Fatalf("expected exactly 1 dispatch across two runs, got %d", len(tt.captured))
	}
}

// Failure: the dispatcher gets no clear answer → row stays unsynced,
// last_error populated. Stripe may have it, so no attempt is spent and
// the outcome is marked unknown. It waits before it is tried again, then
// goes.
func TestMeteredSync_FailureRetries(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev", "cus_fail")
	_ = tt.queue(ctx, lic, ent, "2026-05", 3)

	tt.failNext = errors.New("rate_limited")
	pushed := tt.syncer.RunOnce(ctx, 10)
	if pushed != 0 {
		t.Fatalf("failed push should report 0, got %d", pushed)
	}
	rows, _ := tt.store.ListMeteredBilling(ctx, lic.ID)
	if rows[0].Synced {
		t.Fatal("row should remain unsynced after failure")
	}
	if rows[0].Attempts != 0 {
		t.Fatalf("attempts=0 expected, got %d", rows[0].Attempts)
	}
	if rows[0].LastError == "" {
		t.Fatal("last_error should be populated")
	}
	if rows[0].UnknownSince == nil {
		t.Fatal("unknown_since should be set: Stripe may have the event")
	}
	if rows[0].NextAttemptAt == nil || !rows[0].NextAttemptAt.After(time.Now()) {
		t.Fatalf("next_attempt_at = %v, want later than now", rows[0].NextAttemptAt)
	}

	// Waiting: the next run leaves it.
	if pushed = tt.syncer.RunOnce(ctx, 10); pushed != 0 {
		t.Fatalf("a run before the wait is over pushed %d, want 0", pushed)
	}
	// The wait over, with the dispatcher healthy → succeeds.
	tt.makeDue(t, ctx)
	pushed = tt.syncer.RunOnce(ctx, 10)
	if pushed != 1 {
		t.Fatalf("retry should push, got %d", pushed)
	}
}

// Attempts ceiling: once a row hits maxAttempts the syncer skips
// it. Without this, a poison-pill row would burn Stripe rate budget
// indefinitely.
func TestMeteredSync_MaxAttemptsCeiling(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev", "cus_max")
	_ = tt.queue(ctx, lic, ent, "2026-05", 5)

	// Manually wind attempts up to the ceiling. Use NewRaw to keep
	// the test SQL transparent — Model((*T)(nil)).Set("attempts = ?")
	// in bun produces an alias-prefixed column the optimiser
	// sometimes refuses.
	rows, _ := tt.store.ListMeteredBilling(ctx, lic.ID)
	if _, err := tt.store.DB.NewRaw(
		"UPDATE metered_events SET attempts = 3 WHERE id = ?", rows[0].ID,
	).Exec(ctx); err != nil {
		t.Fatalf("seed ceiling attempts: %v", err)
	}

	tt.failNext = errors.New("should_not_be_called")
	pushed := tt.syncer.RunOnce(ctx, 10)
	if pushed != 0 {
		t.Fatalf("ceiling row should not push, got %d", pushed)
	}
	if len(tt.captured) != 0 {
		t.Fatal("dispatcher must not be called for capped row")
	}
	// failNext was untouched (no call) — confirms.
	if tt.failNext == nil {
		t.Fatal("dispatcher must not consume the failNext slot")
	}
}

// Edge case: license missing stripe_customer_id (self-hosted /
// non-Stripe). The row would otherwise loop forever; the syncer
// marks it synced with a sentinel external_id and moves on.
func TestMeteredSync_NoStripeCustomer(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev", "") // empty customer id
	_ = tt.queue(ctx, lic, ent, "2026-05", 2)
	pushed := tt.syncer.RunOnce(ctx, 10)
	if pushed != 0 {
		t.Fatalf("no-customer row should not count as 'pushed', got %d", pushed)
	}
	rows, _ := tt.store.ListMeteredBilling(ctx, lic.ID)
	if !rows[0].Synced {
		t.Fatal("no-customer row should be marked synced to drain the queue")
	}
	if rows[0].ExternalID != "no_stripe_customer" {
		t.Fatalf("expected sentinel external_id, got %q", rows[0].ExternalID)
	}
}

// Usage goes to the meter and customer it was recorded against: what an
// admin does to the entitlement or the license before the row syncs
// changes how later usage is billed, not this. Recorded through
// RecordUsage, the path the API takes.
func TestMeteredSync_UsageKeepsWhereItWasRecorded(t *testing.T) {
	cases := []struct {
		name   string
		change func(t *testing.T, s *store.Store, ctx context.Context, lic *model.License, ent *model.Entitlement)
	}{
		{"meter renamed", func(t *testing.T, s *store.Store, ctx context.Context, _ *model.License, ent *model.Entitlement) {
			ent.StripeMeterEventName = "ev_replacement"
			if err := s.UpdateEntitlement(ctx, ent); err != nil {
				t.Fatal(err)
			}
		}},
		{"meter cleared", func(t *testing.T, s *store.Store, ctx context.Context, _ *model.License, ent *model.Entitlement) {
			ent.StripeMeterEventName = ""
			if err := s.UpdateEntitlement(ctx, ent); err != nil {
				t.Fatal(err)
			}
		}},
		{"entitlement deleted", func(t *testing.T, s *store.Store, ctx context.Context, _ *model.License, ent *model.Entitlement) {
			if err := s.DeleteEntitlement(ctx, ent.ID); err != nil {
				t.Fatal(err)
			}
		}},
		{"license moved to a plan without the meter", func(t *testing.T, s *store.Store, ctx context.Context, lic *model.License, _ *model.Entitlement) {
			plan := &model.Plan{ProductID: lic.ProductID, Name: "Basic", Slug: "basic-" + strconv.FormatInt(time.Now().UnixNano(), 36),
				LicenseType: "subscription", LicenseModel: "standard", MaxActivations: 5}
			if err := s.CreatePlan(ctx, plan); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB.NewRaw("UPDATE licenses SET plan_id = ? WHERE id = ?", plan.ID, lic.ID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
		}},
		{"license given another customer", func(t *testing.T, s *store.Store, ctx context.Context, lic *model.License, _ *model.Entitlement) {
			if _, err := s.DB.NewRaw("UPDATE licenses SET stripe_customer_id = 'cus_other' WHERE id = ?", lic.ID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tt, ctx := setupMeteredTest(t)
			lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_original", "cus_original")
			us := NewUsageService(tt.store, NewWebhookService(tt.store, slog.Default(), time.Second, 1, true), nil, slog.Default(), 0)
			if _, err := us.RecordUsage(ctx, RecordUsageInput{LicenseKey: lic.LicenseKey, Feature: "api_calls", Quantity: 7}); err != nil {
				t.Fatalf("record usage: %v", err)
			}

			c.change(t, tt.store, ctx, lic, ent)

			if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 1 {
				t.Fatalf("pushed %d, want the recorded usage sent", pushed)
			}
			ev := tt.captured[0]
			if ev.EventName != "ev_original" || ev.CustomerID != "cus_original" || ev.Quantity != 7 {
				t.Fatalf("sent %+v, want 7 to ev_original for cus_original", ev)
			}
		})
	}
}

// A row queued before the meter and customer were kept with it goes
// where the license points when it syncs, as before; with no meter
// there any more it drains.
func TestMeteredSync_RowQueuedBeforeTheUpgrade(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_now", "cus_now")
	if err := tt.store.InsertMeteredEvent(ctx, lic.ID, "api_calls", "2026-05", "", "", 3); err != nil {
		t.Fatal(err)
	}
	if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 1 {
		t.Fatalf("pushed %d, want 1", pushed)
	}
	if ev := tt.captured[0]; ev.EventName != "ev_now" || ev.CustomerID != "cus_now" || ev.Quantity != 3 {
		t.Fatalf("sent %+v, want 3 to the license's meter and customer", ev)
	}

	if err := tt.store.InsertMeteredEvent(ctx, lic.ID, "api_calls", "2026-05", "", "", 4); err != nil {
		t.Fatal(err)
	}
	ent.StripeMeterEventName = ""
	if err := tt.store.UpdateEntitlement(ctx, ent); err != nil {
		t.Fatal(err)
	}
	tt.syncer.RunOnce(ctx, 10)
	if len(tt.captured) != 1 {
		t.Fatalf("Stripe saw %d events, want none for the row with no meter", len(tt.captured))
	}
	rows, _ := tt.store.ListMeteredBilling(ctx, lic.ID)
	for _, r := range rows {
		if r.Quantity == 4 && (!r.Synced || r.ExternalID != "no_event_name") {
			t.Fatalf("row with no meter should drain with the sentinel, got %+v", r)
		}
	}
}

// Usage recorded before the license had a Stripe customer goes to the
// customer it has when the row syncs, as before.
func TestMeteredSync_CustomerAddedAfterTheUsage(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_late", "")
	if err := tt.queue(ctx, lic, ent, "2026-05", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := tt.store.DB.NewRaw("UPDATE licenses SET stripe_customer_id = 'cus_late' WHERE id = ?", lic.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 1 {
		t.Fatalf("pushed %d, want 1", pushed)
	}
	if ev := tt.captured[0]; ev.EventName != "ev_late" || ev.CustomerID != "cus_late" {
		t.Fatalf("sent %+v, want ev_late for cus_late", ev)
	}
}

// A row queued with no customer is pushed where the license pointed at
// its first push, and kept there: a retry of a push Stripe may have
// taken carries the same key and must carry the same customer, though
// the license has moved to another one since.
func TestMeteredSync_ResolvedDestinationKeptForRetries(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_kept", "")
	id := queueOne(t, tt, ctx, lic, ent)
	setCustomer := func(c string) {
		t.Helper()
		if _, err := tt.store.DB.NewRaw("UPDATE licenses SET stripe_customer_id = ? WHERE id = ?", c, lic.ID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	setCustomer("cus_first")
	var sent []stripeMeterEvent
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		sent = append(sent, in)
		if len(sent) == 1 {
			return "", errors.New("connection reset by peer")
		}
		return tt.dispatch(ctx, in)
	}
	tt.syncer.RunOnce(ctx, 10)
	setCustomer("cus_second")
	tt.makeDue(t, ctx)
	tt.syncer.RunOnce(ctx, 10)
	if len(sent) != 2 {
		t.Fatalf("pushed %d times, want 2", len(sent))
	}
	if sent[1].CustomerID != "cus_first" || sent[1].IdempotencyKey != sent[0].IdempotencyKey {
		t.Fatalf("retry went to %q with key %q, want cus_first with %q", sent[1].CustomerID, sent[1].IdempotencyKey, sent[0].IdempotencyKey)
	}
	if !meteredRow(t, tt, ctx, id).Synced {
		t.Fatal("row not synced")
	}
}

// A customer looked up on the license that Stripe refused is not kept:
// once the license is corrected, the row goes to the new customer.
func TestMeteredSync_RefusedFallbackDestinationLookedUpAgain(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_fix", "")
	id := queueOne(t, tt, ctx, lic, ent)
	setCustomer := func(c string) {
		t.Helper()
		if _, err := tt.store.DB.NewRaw("UPDATE licenses SET stripe_customer_id = ? WHERE id = ?", c, lic.ID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	setCustomer("cus_wrong")
	var sent []string
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		sent = append(sent, in.CustomerID)
		if in.CustomerID == "cus_wrong" {
			return "", &stripe.Error{HTTPStatusCode: http.StatusBadRequest, Msg: "No such customer: 'cus_wrong'"}
		}
		return tt.dispatch(ctx, in)
	}
	tt.syncer.RunOnce(ctx, 10)
	if r := meteredRow(t, tt, ctx, id); r.StripeCustomerID != "" || r.UnknownSince != nil {
		t.Fatalf("after the refusal: customer %q, unknown_since %v; want both cleared", r.StripeCustomerID, r.UnknownSince)
	}
	setCustomer("cus_right")
	tt.makeDue(t, ctx)
	tt.syncer.RunOnce(ctx, 10)
	if len(sent) != 2 || sent[1] != "cus_right" {
		t.Fatalf("sent to %v, want cus_wrong then cus_right", sent)
	}
	if !meteredRow(t, tt, ctx, id).Synced {
		t.Fatal("row not synced")
	}
}

// Legacy row: identifier empty (pre-migration aggregate-style row).
// Drained with a sentinel so the queue doesn't stall on historical
// data the new dispatcher can't safely push.
func TestMeteredSync_LegacyEmptyIdentifier(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, _ := seedMeteredLicense(t, tt.store, ctx, "ev", "cus_L")

	// Insert manually so we can leave identifier empty.
	row := &model.MeteredBilling{
		ID:        "legacy-" + strconv.FormatInt(time.Now().UnixNano(), 10),
		LicenseID: lic.ID, Feature: "api_calls", Quantity: 99, PeriodKey: "2026-04",
	}
	if _, err := tt.store.DB.NewInsert().Model(row).Exec(ctx); err != nil {
		t.Fatalf("manual insert: %v", err)
	}

	tt.syncer.RunOnce(ctx, 10)
	rows, _ := tt.store.ListMeteredBilling(ctx, lic.ID)
	// The legacy row should be synced with the legacy sentinel.
	var found bool
	for _, r := range rows {
		if r.ID == row.ID {
			found = true
			if !r.Synced || r.ExternalID != "legacy_no_identifier" {
				t.Fatalf("legacy row drain sentinel wrong: %+v", r)
			}
		}
	}
	if !found {
		t.Fatal("legacy row missing from listing")
	}
	if len(tt.captured) != 0 {
		t.Fatal("dispatcher must not be called for legacy rows")
	}
}

// A row that has exhausted its attempts must not occupy a slot in the
// batch: with created_at ordering, enough dead rows would starve every
// live one behind them.
func TestMeteredSync_DeadRowsDoNotStarveTheBatch(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "api_calls_meter", "cus_TEST_dead")

	// Two dead rows first (attempts at the ceiling), then one live row.
	for range 2 {
		if err := tt.queue(ctx, lic, ent, "2026-01", 1); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	if _, err := tt.store.DB.NewRaw("UPDATE metered_events SET attempts = ? WHERE license_id = ? AND synced = false", tt.syncer.maxAttempts, lic.ID).Exec(ctx); err != nil {
		t.Fatalf("age rows: %v", err)
	}
	if err := tt.queue(ctx, lic, ent, "2026-02", 5); err != nil {
		t.Fatalf("insert live: %v", err)
	}

	if pushed := tt.syncer.RunOnce(ctx, 2); pushed != 1 {
		t.Fatalf("limit 2 with 2 dead rows ahead: pushed %d, want 1 (the live row)", pushed)
	}
}

// Passes running at once on several replicas push each row once and
// count one attempt for it, not one per replica: one runs, the others
// find it running and leave the rows to it.
func TestMeteredSync_OnePassAtATime(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_once", "cus_once")
	for range 5 {
		if err := tt.queue(ctx, lic, ent, "2026-05", 1); err != nil {
			t.Fatal(err)
		}
	}
	held := make(chan struct{})
	unblock := make(chan struct{})
	var once sync.Once
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		once.Do(func() { close(held); <-unblock })
		return tt.dispatch(ctx, in)
	}
	done := make(chan int, 1)
	go func() { done <- tt.syncer.RunOnce(ctx, 10) }()
	<-held // the first pass is pushing, and holds the lock
	other := &MeteredBillingSyncer{store: tt.store, logger: tt.syncer.logger, dispatch: tt.dispatch, maxAttempts: 3}
	if pushed := other.RunOnce(ctx, 10); pushed != 0 {
		t.Errorf("a second pass while the first runs pushed %d, want 0", pushed)
	}
	close(unblock)
	if pushed := <-done; pushed != 5 {
		t.Errorf("the first pass pushed %d, want 5", pushed)
	}
	if len(tt.captured) != 5 {
		t.Errorf("Stripe saw %d events, want each of the 5 once", len(tt.captured))
	}
	var attempts int
	if err := tt.store.DB.NewRaw("SELECT coalesce(sum(attempts), 0) FROM metered_events WHERE license_id = ?", lic.ID).Scan(ctx, &attempts); err != nil || attempts > 5 {
		t.Errorf("attempts = %d, %v; want at most one per row", attempts, err)
	}
	// Released: the next pass runs.
	if err := tt.queue(ctx, lic, ent, "2026-05", 1); err != nil {
		t.Fatal(err)
	}
	if pushed := other.RunOnce(ctx, 10); pushed != 1 {
		t.Errorf("a pass after the first finished pushed %d, want 1", pushed)
	}
}

// A pass sends the whole queue, a batch at a time, not one batch; and a
// row that fails is tried once in the pass, not again for every batch.
func TestMeteredSync_SendsTheWholeQueue(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_all", "cus_all")
	for range 25 {
		if err := tt.queue(ctx, lic, ent, "2026-05", 1); err != nil {
			t.Fatal(err)
		}
	}
	tt.failNext = errors.New("stripe: temporary")
	calls := 0
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		calls++
		return tt.dispatch(ctx, in)
	}
	if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 24 {
		t.Fatalf("pushed %d in one pass of batches of 10, want the 24 that did not fail", pushed)
	}
	if calls != 25 {
		t.Fatalf("pushes tried = %d, want each of the 25 rows once", calls)
	}
	var waiting int
	if err := tt.store.DB.NewRaw("SELECT count(*) FROM metered_events WHERE license_id = ? AND synced = false", lic.ID).Scan(ctx, &waiting); err != nil {
		t.Fatal(err)
	}
	if waiting != 1 {
		t.Fatalf("waiting rows = %d, want the one that failed", waiting)
	}
	tt.makeDue(t, ctx)
	if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 1 {
		t.Fatalf("the next pass pushed %d, want the one left", pushed)
	}
}

// Stripe failing every push ends the pass after a run of failures, not
// at the end of the queue: the rest waits for the next pass.
func TestMeteredSync_RunOfFailuresEndsThePass(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_down", "cus_down")
	for range 30 {
		if err := tt.queue(ctx, lic, ent, "2026-05", 1); err != nil {
			t.Fatal(err)
		}
	}
	tries := 0
	tt.syncer.dispatch = func(context.Context, stripeMeterEvent) (string, error) {
		tries++
		return "", errors.New("stripe: unreachable")
	}
	tt.syncer.RunOnce(ctx, 5)
	if tries != meteredFailuresEndPass {
		t.Fatalf("pushes tried with Stripe down = %d, want the pass to end after %d", tries, meteredFailuresEndPass)
	}
}

// A run of rows Stripe refuses on their own merits (a customer it does
// not know) does not end the pass: the rows behind them, other
// customers' usage, are still sent in the same pass.
func TestMeteredSync_RefusedRowsDoNotHoldTheQueue(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	gone, goneEnt := seedMeteredLicense(t, tt.store, ctx, "ev_gone", "cus_gone")
	good, goodEnt := seedMeteredLicense(t, tt.store, ctx, "ev_good", "cus_good")
	for range 30 {
		if err := tt.queue(ctx, gone, goneEnt, "2026-05", 1); err != nil {
			t.Fatal(err)
		}
	}
	for range 20 {
		if err := tt.queue(ctx, good, goodEnt, "2026-05", 1); err != nil {
			t.Fatal(err)
		}
	}
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		if in.CustomerID == "cus_gone" {
			return "", &stripe.Error{HTTPStatusCode: http.StatusBadRequest, Msg: "No such customer"}
		}
		return tt.dispatch(ctx, in)
	}
	if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 20 {
		t.Fatalf("pushed %d in one pass, want the good customer's 20 behind the refused 30", pushed)
	}
}

// The account's key refused (401, or 403 for a restricted key short of a
// permission) is Stripe refusing every row, not this one: it ends the
// pass after a run, rather than spending every queued row's retries.
func TestMeteredSync_KeyRefusedEndsThePass(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		tt, ctx := setupMeteredTest(t)
		lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_key", "cus_key")
		for range 30 {
			if err := tt.queue(ctx, lic, ent, "2026-05", 1); err != nil {
				t.Fatal(err)
			}
		}
		tries := 0
		tt.syncer.dispatch = func(context.Context, stripeMeterEvent) (string, error) {
			tries++
			return "", &stripe.Error{HTTPStatusCode: status, Msg: "Invalid API Key provided"}
		}
		tt.syncer.RunOnce(ctx, 5)
		if tries != meteredFailuresEndPass {
			t.Errorf("status %d: pushes tried = %d, want the pass to end after %d", status, tries, meteredFailuresEndPass)
		}
	}
}

// Rows drained without asking Stripe (no customer) do not end a run of
// Stripe failures: with Stripe down the pass still ends after a run.
func TestMeteredSync_DrainedRowsDoNotResetTheRun(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	billed, billedEnt := seedMeteredLicense(t, tt.store, ctx, "ev_mixed", "cus_mixed")
	unbilled, unbilledEnt := seedMeteredLicense(t, tt.store, ctx, "ev_none", "")
	for i := range 60 {
		lic, ent := billed, billedEnt
		if i%5 == 4 {
			lic, ent = unbilled, unbilledEnt
		}
		if err := tt.queue(ctx, lic, ent, "2026-05", 1); err != nil {
			t.Fatal(err)
		}
	}
	tries := 0
	tt.syncer.dispatch = func(context.Context, stripeMeterEvent) (string, error) {
		tries++
		return "", errors.New("stripe: unreachable")
	}
	tt.syncer.RunOnce(ctx, 7)
	if tries != meteredFailuresEndPass {
		t.Fatalf("pushes tried with Stripe down = %d, want %d despite the drained rows between them", tries, meteredFailuresEndPass)
	}
}

// meteredRow reads one row back by its identifier.
func meteredRow(t *testing.T, tt *meteredTestSetup, ctx context.Context, identifier string) *model.MeteredBilling {
	t.Helper()
	r := new(model.MeteredBilling)
	if err := tt.store.DB.NewSelect().Model(r).Where("identifier = ?", identifier).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	return r
}

func queueOne(t *testing.T, tt *meteredTestSetup, ctx context.Context, lic *model.License, ent *model.Entitlement) string {
	t.Helper()
	if err := tt.queue(ctx, lic, ent, "2026-05", 1); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := tt.store.DB.NewRaw("SELECT identifier FROM metered_events WHERE license_id = ? ORDER BY created_at DESC, id DESC LIMIT 1", lic.ID).Scan(ctx, &id); err != nil {
		t.Fatal(err)
	}
	return id
}

// An outage in which Stripe refuses the account (the key, the rate
// limit) never got the events: however many passes it lasts, no row
// spends an attempt or starts the unknown-outcome clock, and all go once
// it is over (#232).
func TestMeteredSync_AccountRefusalSpendsNothing(t *testing.T) {
	// 429 has its own tests: it leaves a customer's other rows for the
	// next pass (see TestMeteredSync_RateLimitedCustomerDoesNotHoldOthers).
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		tt, ctx := setupMeteredTest(t)
		lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_acct", "cus_acct")
		a, b := queueOne(t, tt, ctx, lic, ent), queueOne(t, tt, ctx, lic, ent)
		tt.syncer.dispatch = func(context.Context, stripeMeterEvent) (string, error) {
			return "", &stripe.Error{HTTPStatusCode: status, Msg: "refused"}
		}
		for range tt.syncer.maxAttempts + 2 {
			tt.syncer.RunOnce(ctx, 10)
			tt.makeDue(t, ctx)
		}
		for _, id := range []string{a, b} {
			r := meteredRow(t, tt, ctx, id)
			if r.Attempts != 0 || r.UnknownSince != nil || r.LastError == "" {
				t.Fatalf("status %d: row after the outage: attempts=%d unknown_since=%v last_error=%q; want 0, none, recorded",
					status, r.Attempts, r.UnknownSince, r.LastError)
			}
		}
		tt.syncer.dispatch = tt.dispatch
		if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 2 {
			t.Fatalf("status %d: pushed %d once Stripe takes them, want 2", status, pushed)
		}
	}
}

// A refusal of the row itself spends an attempt and the wait doubles.
func TestMeteredSync_RowRefusalBacksOff(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_backoff", "cus_backoff")
	id := queueOne(t, tt, ctx, lic, ent)
	tt.syncer.dispatch = func(context.Context, stripeMeterEvent) (string, error) {
		return "", &stripe.Error{HTTPStatusCode: http.StatusBadRequest, Msg: "No such customer"}
	}
	var waits []time.Duration
	for range 2 {
		tt.syncer.RunOnce(ctx, 10)
		r := meteredRow(t, tt, ctx, id)
		if r.NextAttemptAt == nil {
			t.Fatal("next_attempt_at not set")
		}
		waits = append(waits, time.Until(*r.NextAttemptAt))
		tt.makeDue(t, ctx)
	}
	if r := meteredRow(t, tt, ctx, id); r.Attempts != 2 || r.UnknownSince != nil {
		t.Fatalf("attempts=%d unknown_since=%v, want 2 and none", r.Attempts, r.UnknownSince)
	}
	if waits[0] < 4*time.Minute || waits[0] > 6*time.Minute || waits[1] < 9*time.Minute || waits[1] > 11*time.Minute {
		t.Fatalf("waits = %v, want about 5 then 10 minutes", waits)
	}
}

// Rows failing at the head of the queue wait, so the next pass sends
// the rows behind them instead of ending on the same failures again.
func TestMeteredSync_FailingHeadDoesNotHoldTheQueue(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_head", "cus_head")
	bad := map[string]bool{}
	for range meteredFailuresEndPass {
		bad[queueOne(t, tt, ctx, lic, ent)] = true
	}
	for range 3 {
		queueOne(t, tt, ctx, lic, ent)
	}
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		if bad[in.Identifier] {
			return "", &stripe.Error{HTTPStatusCode: http.StatusInternalServerError, Msg: "boom"}
		}
		return tt.dispatch(ctx, in)
	}
	if pushed := tt.syncer.RunOnce(ctx, 5); pushed != 0 {
		t.Fatalf("first pass pushed %d, want 0: it ends on the failing head", pushed)
	}
	if pushed := tt.syncer.RunOnce(ctx, 5); pushed != 3 {
		t.Fatalf("next pass pushed %d, want the 3 rows behind the waiting head", pushed)
	}
}

// Once a row's wait is over it goes before newer rows: a steady stream
// of new usage cannot keep old usage from Stripe.
func TestMeteredSync_OldRowGoesFirstOnceDue(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_old", "cus_old")
	old := queueOne(t, tt, ctx, lic, ent)
	tt.failNext = &stripe.Error{HTTPStatusCode: http.StatusServiceUnavailable, Msg: "unavailable"}
	tt.syncer.RunOnce(ctx, 10)
	for range 5 {
		queueOne(t, tt, ctx, lic, ent)
	}
	tt.makeDue(t, ctx)
	if pushed := tt.syncer.RunOnce(ctx, 2); pushed != 6 {
		t.Fatalf("pushed %d, want all 6", pushed)
	}
	if tt.captured[0].Identifier != old {
		t.Fatalf("first event sent = %s, want the old row %s", tt.captured[0].Identifier, old)
	}
}

// A push with no clear answer may have been recorded: it is resent while
// Stripe still dedupes its identifier, and not after. Then it is
// stopped, not sent, so it cannot be billed twice.
func TestMeteredSync_UnknownOutcomeResentOnlyWithinDedupeWindow(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_unknown", "cus_unknown")
	inside, outside := queueOne(t, tt, ctx, lic, ent), queueOne(t, tt, ctx, lic, ent)
	tt.syncer.dispatch = func(context.Context, stripeMeterEvent) (string, error) {
		return "", errors.New("connection reset")
	}
	tt.syncer.RunOnce(ctx, 10)
	for id, age := range map[string]string{inside: "22 hours", outside: "24 hours"} {
		if r := meteredRow(t, tt, ctx, id); r.UnknownSince == nil || r.Attempts != 0 {
			t.Fatalf("after no answer: unknown_since=%v attempts=%d, want set and 0", r.UnknownSince, r.Attempts)
		}
		if _, err := tt.store.DB.NewRaw("UPDATE metered_events SET unknown_since = now() - ?::interval, created_at = now() - interval '2 days', next_attempt_at = NULL WHERE identifier = ?", age, id).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	tt.syncer.dispatch = tt.dispatch
	if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 1 {
		t.Fatalf("pushed %d, want only the row still inside the window", pushed)
	}
	if len(tt.captured) != 1 || tt.captured[0].Identifier != inside {
		t.Fatalf("sent %v, want only %s", tt.captured, inside)
	}
	r := meteredRow(t, tt, ctx, outside)
	if r.Synced || r.Attempts < tt.syncer.maxAttempts || !strings.Contains(r.LastError, outside) {
		t.Fatalf("row past the window: synced=%v attempts=%d last_error=%q; want stopped, naming its identifier", r.Synced, r.Attempts, r.LastError)
	}
	// And it stays stopped.
	tt.makeDue(t, ctx)
	if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 0 {
		t.Fatalf("a later pass pushed %d, want the stopped row left alone", pushed)
	}
}

// Stripe took the event but marking it synced failed: it is resent only
// within the dedupe window, like any push with an unknown outcome.
func TestMeteredSync_TakenButNotMarkedIsUnknown(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_mark", "cus_mark")
	id := queueOne(t, tt, ctx, lic, ent)
	healthy := tt.store.DB
	tt.store.DB = healthy.WithQueryHook(failMarkSynced{})
	tt.syncer.RunOnce(ctx, 10)
	tt.store.DB = healthy
	if len(tt.captured) != 1 {
		t.Fatalf("Stripe saw %d events, want 1", len(tt.captured))
	}
	if r := meteredRow(t, tt, ctx, id); r.Synced || r.UnknownSince == nil || r.Attempts != 0 {
		t.Fatalf("synced=%v unknown_since=%v attempts=%d; want unsynced, unknown, 0", r.Synced, r.UnknownSince, r.Attempts)
	}
}

// failMarkSynced fails the update that marks a metered row synced.
type failMarkSynced struct{}

func (failMarkSynced) BeforeQuery(ctx context.Context, e *bun.QueryEvent) context.Context {
	if strings.Contains(e.Query, "synced = true") {
		failed, cancel := context.WithCancel(ctx)
		cancel()
		return failed
	}
	return ctx
}

func (failMarkSynced) AfterQuery(context.Context, *bun.QueryEvent) {}

// The possibly-sent mark is written before the push goes: a process that
// dies once Stripe has the event leaves the row counted as possibly
// sent, not as never sent. Stripe known not to have it, the mark this
// push wrote comes off; one an earlier push wrote stays.
func TestMeteredSync_MarkedPossiblySentBeforePush(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_wal", "cus_wal")
	fresh, earlier := queueOne(t, tt, ctx, lic, ent), queueOne(t, tt, ctx, lic, ent)
	if _, err := tt.store.DB.NewRaw("UPDATE metered_events SET created_at = now() - interval '2 hours', unknown_since = now() - interval '1 hour' WHERE identifier = ?", earlier).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	marked := map[string]bool{}
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		marked[in.Identifier] = meteredRow(t, tt, ctx, in.Identifier).UnknownSince != nil
		return "", &stripe.Error{HTTPStatusCode: http.StatusUnauthorized, Msg: "Invalid API Key provided"}
	}
	tt.syncer.RunOnce(ctx, 10)
	if !marked[fresh] || !marked[earlier] {
		t.Fatalf("marked possibly sent while pushing: %v, want both", marked)
	}
	if r := meteredRow(t, tt, ctx, fresh); r.UnknownSince != nil {
		t.Fatalf("fresh row after a 401: unknown_since = %v, want the mark off", r.UnknownSince)
	}
	if r := meteredRow(t, tt, ctx, earlier); r.UnknownSince == nil || time.Since(*r.UnknownSince) < 50*time.Minute {
		t.Fatalf("row an earlier push marked: unknown_since = %v, want the earlier mark kept", r.UnknownSince)
	}
}

// A caller that gives up (an admin's request cancelled) once Stripe has
// the event still gets the row marked synced.
func TestMeteredSync_CallerCancelledAfterStripeTookIt(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_cancel", "cus_cancel")
	id := queueOne(t, tt, ctx, lic, ent)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	tt.syncer.dispatch = func(dctx context.Context, in stripeMeterEvent) (string, error) {
		ext, err := tt.dispatch(dctx, in)
		cancel()
		return ext, err
	}
	tt.syncer.RunOnce(cctx, 10)
	if r := meteredRow(t, tt, ctx, id); !r.Synced {
		t.Fatalf("row Stripe took, caller cancelled: synced = false, want true (last_error %q)", r.LastError)
	}
}

// Upgrading: a row an earlier version did not mark synced may be in
// Stripe already, tried or not (pushed, then the process died before
// writing), so the migration counts it as possibly sent since it was
// created. Inside Stripe's window it is resent; past it, stopped, not
// resent. A legacy row with no identifier is drained as before.
func TestMeteredSync_MigrationGuardsRowsTriedBefore(t *testing.T) {
	tt, ctx := scratchMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_upgrade", "cus_upgrade")
	ids := map[string]string{}
	for name, set := range map[string]string{
		"tried, old":          "attempts = 2, created_at = now() - interval '2 days'",
		"untried, old":        "attempts = 0, created_at = now() - interval '2 days'",
		"failed before, old":  "attempts = 1, created_at = now() - interval '2 days', last_error = 'license lookup: connection refused'",
		"tried, recent":       "attempts = 1, created_at = now() - interval '1 hour'",
		"untried, recent":     "attempts = 0, created_at = now() - interval '1 hour'",
		"legacy, no identity": "attempts = 2, created_at = now() - interval '2 days', identifier = ''",
	} {
		id := queueOne(t, tt, ctx, lic, ent)
		ids[name] = id
		if _, err := tt.store.DB.NewRaw("UPDATE metered_events SET "+set+", unknown_since = NULL, next_attempt_at = NULL WHERE id = ?", id).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// Back to before the migration, with these rows as an earlier
	// version left them, then up again.
	for _, f := range []string{"20261204_metered_retry_schedule.down.sql", "20261204_metered_retry_schedule.up.sql"} {
		up, err := os.ReadFile("../../db/migrations/" + f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tt.store.DB.ExecContext(ctx, string(up)); err != nil {
			t.Fatalf("migration %s: %v", f, err)
		}
	}
	tt.syncer.RunOnce(ctx, 10)
	sent := map[string]bool{}
	for _, ev := range tt.captured {
		sent[ev.Identifier] = true
	}
	for name, want := range map[string]bool{
		"tried, old": false, "untried, old": false, "failed before, old": false,
		"tried, recent": true, "untried, recent": true,
	} {
		if sent[ids[name]] != want {
			t.Errorf("%s: sent = %v, want %v", name, sent[ids[name]], want)
		}
	}
	var r struct {
		Synced   bool
		Attempts int
	}
	for _, name := range []string{"tried, old", "untried, old", "failed before, old"} {
		if err := tt.store.DB.NewRaw("SELECT synced, attempts FROM metered_events WHERE id = ?", ids[name]).Scan(ctx, &r); err != nil {
			t.Fatal(err)
		}
		if r.Synced || r.Attempts < tt.syncer.maxAttempts {
			t.Errorf("%s: synced=%v attempts=%d, want stopped for a check", name, r.Synced, r.Attempts)
		}
	}
	if err := tt.store.DB.NewRaw("SELECT synced, attempts FROM metered_events WHERE id = ?", ids["legacy, no identity"]).Scan(ctx, &r); err != nil || !r.Synced {
		t.Errorf("legacy row with no identifier: synced = %v (%v), want drained as before", r.Synced, err)
	}
}

// A long message cut to fit last_error is cut on a character:
// PostgreSQL refuses invalid UTF-8, and the update also records what the
// push came to. 512 bytes falls inside the 171st three-byte character.
func TestMeteredSync_LongMultibyteErrorStillRecorded(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_utf8", "cus_utf8")
	id := queueOne(t, tt, ctx, lic, ent)
	before := meteredRow(t, tt, ctx, id)
	if err := tt.store.MarkMeteredSending(ctx, id, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := tt.store.RecordMeteredNotSent(ctx, before.ID, strings.Repeat("密", 200), before, meteredUnknownResendWindow-meteredLastRetryMargin); err != nil {
		t.Fatalf("recording a long multibyte error: %v", err)
	}
	r := meteredRow(t, tt, ctx, id)
	if r.UnknownSince != nil || !utf8.ValidString(r.LastError) || len(r.LastError) != 510 {
		t.Fatalf("unknown_since=%v last_error %d bytes; want the mark off and 170 characters kept", r.UnknownSince, len(r.LastError))
	}
}

// A 429 may be one customer's limit: the rest of that customer's rows
// wait for the next pass without a request, and other customers' rows
// still go in this one. Nothing is spent.
func TestMeteredSync_RateLimitedCustomerDoesNotHoldOthers(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	licA, entA := seedMeteredLicense(t, tt.store, ctx, "ev_throttle_a", "cus_throttle_a")
	licB, entB := seedMeteredLicense(t, tt.store, ctx, "ev_throttle_b", "cus_throttle_b")
	var throttled []string
	for range meteredFailuresEndPass + 2 {
		throttled = append(throttled, queueOne(t, tt, ctx, licA, entA))
	}
	for range 3 {
		queueOne(t, tt, ctx, licB, entB)
	}
	requestsA := 0
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		if in.CustomerID == "cus_throttle_a" {
			requestsA++
			return "", stripe429("resource-specific")
		}
		return tt.dispatch(ctx, in)
	}
	if pushed := tt.syncer.RunOnce(ctx, 5); pushed != 3 {
		t.Fatalf("pushed %d, want the other customer's 3 rows in the same pass", pushed)
	}
	if requestsA != 1 {
		t.Fatalf("requests for the throttled customer = %d, want 1", requestsA)
	}
	first := meteredRow(t, tt, ctx, throttled[0])
	if first.Attempts != 0 || first.UnknownSince != nil || first.NextAttemptAt == nil {
		t.Fatalf("throttled row: attempts=%d unknown_since=%v next_attempt_at=%v; want 0, none, waiting", first.Attempts, first.UnknownSince, first.NextAttemptAt)
	}
	if r := meteredRow(t, tt, ctx, throttled[1]); r.NextAttemptAt != nil || r.UnknownSince != nil {
		t.Fatalf("a row left for the next pass was touched: next_attempt_at=%v unknown_since=%v", r.NextAttemptAt, r.UnknownSince)
	}
}

// A 429 Stripe says is the account's, or gives no reason for, is waited
// out briefly a few times; one that holds ends the pass, however few
// customers the queue holds.
func TestMeteredSync_AccountWideRateLimitEndsThePass(t *testing.T) {
	for _, reason := range []string{"global-rate", "endpoint-concurrency", ""} {
		tt, ctx := setupMeteredTest(t)
		lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_acct_429", "cus_acct_429")
		for range 10 {
			queueOne(t, tt, ctx, lic, ent)
		}
		tried := map[string]int{}
		tt.syncer.dispatch = func(_ context.Context, in stripeMeterEvent) (string, error) {
			tried[in.Identifier]++
			return "", stripe429(reason)
		}
		tt.syncer.RunOnce(ctx, 20)
		// The same row each time, after each wait; then it waits for a
		// later pass, as not sent.
		if len(tried) != 1 {
			t.Errorf("reason %q: rows tried %v, want the first one only", reason, tried)
		}
		for id, n := range tried {
			if n != 1+meteredAccountLimitWaits {
				t.Errorf("reason %q: %d requests, want the pass to end after %d", reason, n, 1+meteredAccountLimitWaits)
			}
			if r := meteredRow(t, tt, ctx, id); r.UnknownSince != nil || r.NextAttemptAt == nil || r.Attempts != 0 {
				t.Errorf("reason %q: row unknown_since=%v next_attempt_at=%v attempts=%d; want not sent, waiting, nothing spent",
					reason, r.UnknownSince, r.NextAttemptAt, r.Attempts)
			}
		}
		if want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}; !slices.Equal(tt.waits, want) {
			t.Errorf("reason %q: waited %v, want %v", reason, tt.waits, want)
		}
	}
}

// A burst that meets the account's per-second limit does not hold the
// queue until the next pass: after a short wait the same row is sent
// again, and the rest go on. Each push Stripe takes starts the waits
// again, so bursts with pushes between them, more of them than the waits
// allowed in a row, do not end it.
func TestMeteredSync_AccountRateLimitBurstIsWaitedOut(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_burst", "cus_burst")
	bursts := meteredAccountLimitWaits + 2
	for range bursts {
		queueOne(t, tt, ctx, lic, ent)
	}
	tried := map[string]int{}
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		// Each row is limited once, then taken.
		if tried[in.Identifier]++; tried[in.Identifier] == 1 {
			return "", stripe429("global-rate")
		}
		return tt.dispatch(ctx, in)
	}
	if pushed := tt.syncer.RunOnce(ctx, 100); pushed != bursts {
		t.Fatalf("pushed %d, want all %d in this pass", pushed, bursts)
	}
	for id, n := range tried {
		if n != 2 {
			t.Fatalf("row %s sent %d times, want twice", id, n)
		}
	}
	if len(tt.waits) != bursts || slices.ContainsFunc(tt.waits, func(d time.Duration) bool { return d != time.Second }) {
		t.Fatalf("waited %v, want %d waits of one second", tt.waits, bursts)
	}
}

// The last row in the queue, limited for a moment, is sent again after
// the wait, not left for a pass minutes away: an admin's sync returns
// with it sent.
func TestMeteredSync_LastRowRetriedAfterAccountLimit(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_last_429", "cus_last_429")
	id := queueOne(t, tt, ctx, lic, ent)
	requests := 0
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		if requests++; requests == 1 {
			return "", stripe429("global-rate")
		}
		return tt.dispatch(ctx, in)
	}
	tt.syncer.wait = func(context.Context, time.Duration) bool {
		// Written before the wait: a process stopping here leaves the
		// row as not sent, not as possibly sent.
		if r := meteredRow(t, tt, ctx, id); r.UnknownSince != nil || r.NextAttemptAt == nil {
			t.Errorf("while waiting: unknown_since=%v next_attempt_at=%v; want not sent, waiting", r.UnknownSince, r.NextAttemptAt)
		}
		return true
	}
	if pushed, _, _ := tt.syncer.TryRunNow(ctx, 10); pushed != 1 || requests != 2 {
		t.Fatalf("pushed %d in %d requests, want 1 in 2", pushed, requests)
	}
	if r := meteredRow(t, tt, ctx, id); !r.Synced {
		t.Fatal("row not synced")
	}
}

// A 429 for a try net/http made again, after the first went out, leaves
// the row possibly sent and still limits the pass as any 429 does: the
// account's is waited out, then ends it; one customer and meter's holds
// only that destination, and neither counts towards ending it otherwise.
func TestMeteredSync_RateLimitAfterResendStillLimits(t *testing.T) {
	for _, tc := range []struct {
		reason         string
		wantA, wantSum int // requests for customer A; rows pushed in all
	}{
		{"global-rate", 1 + meteredAccountLimitWaits, 0},
		{"resource-specific", 1, 3},
	} {
		tt, ctx := setupMeteredTest(t)
		licA, entA := seedMeteredLicense(t, tt.store, ctx, "ev_resend_a", "cus_resend_a")
		licB, entB := seedMeteredLicense(t, tt.store, ctx, "ev_resend_b", "cus_resend_b")
		var rowsA []string
		for range meteredFailuresEndPass + 2 {
			rowsA = append(rowsA, queueOne(t, tt, ctx, licA, entA))
		}
		for range 3 {
			queueOne(t, tt, ctx, licB, entB)
		}
		requestsA := 0
		tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
			if in.CustomerID == "cus_resend_a" {
				requestsA++
				return "", &unknownOutcomeError{err: stripe429(tc.reason)}
			}
			return tt.dispatch(ctx, in)
		}
		pushed := tt.syncer.RunOnce(ctx, 20)
		if requestsA != tc.wantA || pushed != tc.wantSum {
			t.Errorf("%s: %d requests for A, %d pushed; want %d and %d", tc.reason, requestsA, pushed, tc.wantA, tc.wantSum)
		}
		if r := meteredRow(t, tt, ctx, rowsA[0]); r.UnknownSince == nil || r.Attempts != 0 || r.IdempotencyGen != 0 {
			t.Errorf("%s: row tried: unknown_since=%v attempts=%d gen=%d; want possibly sent, nothing spent, same key", tc.reason, r.UnknownSince, r.Attempts, r.IdempotencyGen)
		}
	}
}

// stripe429 is Stripe's 429 with the Stripe-Rate-Limited-Reason given.
func stripe429(reason string) error {
	e := &stripe.Error{HTTPStatusCode: http.StatusTooManyRequests, Msg: "Too many requests"}
	h := http.Header{}
	if reason != "" {
		h.Set("Stripe-Rate-Limited-Reason", reason)
	}
	e.SetLastResponse(&stripe.APIResponse{Header: h})
	return e
}

// A clear answer that the push did not land must take the
// possibly-sent mark off even if the first write of it fails.
func TestMeteredSync_ClearingTheMarkIsRetried(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_clear", "cus_clear")
	id := queueOne(t, tt, ctx, lic, ent)
	healthy := tt.store.DB
	failing := &failOnce{match: "unknown_since = NULL"}
	tt.store.DB = healthy.WithQueryHook(failing)
	tt.failNext = &stripe.Error{HTTPStatusCode: http.StatusUnauthorized, Msg: "Invalid API Key provided"}
	tt.syncer.RunOnce(ctx, 10)
	tt.store.DB = healthy
	if !failing.failed.Load() {
		t.Fatal("the write was never failed")
	}
	if r := meteredRow(t, tt, ctx, id); r.UnknownSince != nil {
		t.Fatalf("unknown_since = %v after a 401, want the mark off", r.UnknownSince)
	}
}

// failOnce fails the first query containing match.
type failOnce struct {
	match  string
	failed atomic.Bool
}

func (f *failOnce) BeforeQuery(ctx context.Context, e *bun.QueryEvent) context.Context {
	if strings.Contains(e.Query, f.match) && f.failed.CompareAndSwap(false, true) {
		failed, cancel := context.WithCancel(ctx)
		cancel()
		return failed
	}
	return ctx
}

func (*failOnce) AfterQuery(context.Context, *bun.QueryEvent) {}

// A push that never got a connection is not an unknown outcome: the row
// keeps no possibly-sent mark. One that got a connection keeps it,
// whatever its last error, as net/http may have sent it before.
func TestMeteredSync_NeverSentFailuresAreNotUnknown(t *testing.T) {
	dnsErr := &url.Error{Op: "Post", URL: "https://api.stripe.com", Err: &net.DNSError{Err: "no such host", Name: "api.stripe.com"}}
	cases := []struct {
		name    string
		err     error
		unknown bool
	}{
		{"never connected", &notSentError{dnsErr}, false},
		{"connected, then a dns error on a resend", dnsErr, true},
		{"sent twice by net/http, then a 429", &unknownOutcomeError{err: stripe429("resource-specific")}, true},
	}
	for _, tc := range cases {
		tt, ctx := setupMeteredTest(t)
		lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_net", "cus_net")
		id := queueOne(t, tt, ctx, lic, ent)
		tt.failNext = tc.err
		tt.syncer.RunOnce(ctx, 10)
		if r := meteredRow(t, tt, ctx, id); (r.UnknownSince != nil) != tc.unknown {
			t.Errorf("%s: unknown_since = %v, want set: %v", tc.name, r.UnknownSince, tc.unknown)
		}
	}
}

// traceConnections counts every connection a call's requests got:
// none when the connection is refused, two when net/http sends the
// request again after a reused connection drops.
func TestTraceConnections(t *testing.T) {
	refused := httptest.NewServer(http.NotFoundHandler())
	refusedURL := refused.URL
	refused.Close()
	var calls atomic.Int32
	dropSecond := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if calls.Add(1) == 2 {
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer dropSecond.Close()
	client := &http.Client{Transport: &http.Transport{}}
	post := func(url string) int32 {
		ctx, connections := traceConnections(context.Background())
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader("x"))
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("x")), nil }
		req.Header.Set("Idempotency-Key", "k") // as the Stripe SDK sends
		if res, err := client.Do(req); err == nil {
			_, _ = io.ReadAll(res.Body)
			res.Body.Close()
		}
		return connections()
	}
	if n := post(refusedURL); n != 0 {
		t.Errorf("refused: %d connections, want 0", n)
	}
	if n := post(dropSecond.URL); n != 1 {
		t.Errorf("first call: %d connections, want 1", n)
	}
	if n := post(dropSecond.URL); n != 2 || calls.Load() != 3 {
		t.Errorf("call sent again by net/http: %d connections, %d requests; want 2, 3", n, calls.Load())
	}
}

// Stripe limits per customer and meter: rows of one license and feature
// going to another meter (the entitlement's meter changed) still go
// when the old meter is throttled.
func TestMeteredSync_RateLimitKeyedByStripeDestination(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_old_meter", "cus_meters")
	queueOne(t, tt, ctx, lic, ent)
	old2 := queueOne(t, tt, ctx, lic, ent)
	newer := queueOne(t, tt, ctx, lic, ent)
	if _, err := tt.store.DB.NewRaw("UPDATE metered_events SET stripe_meter_event_name = 'ev_new_meter' WHERE identifier = ?", newer).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	oldRequests := 0
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		if in.EventName == "ev_old_meter" {
			oldRequests++
			return "", stripe429("resource-specific")
		}
		return tt.dispatch(ctx, in)
	}
	if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 1 {
		t.Fatalf("pushed %d, want the row for the new meter", pushed)
	}
	if oldRequests != 1 {
		t.Fatalf("requests to the throttled meter = %d, want 1", oldRequests)
	}
	if r := meteredRow(t, tt, ctx, old2); r.NextAttemptAt != nil {
		t.Fatalf("row left for the next pass was touched: %v", r.NextAttemptAt)
	}
}

// A pass cancelled part way leaves the rows it had not reached due, so
// a pass started right after sends them.
func TestMeteredSync_CancelledPassLeavesTheRestDue(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_cancel_rest", "cus_cancel_rest")
	for range 4 {
		queueOne(t, tt, ctx, lic, ent)
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	tt.syncer.dispatch = func(dctx context.Context, in stripeMeterEvent) (string, error) {
		cancel()
		return tt.dispatch(dctx, in)
	}
	tt.syncer.RunOnce(cctx, 10)
	tt.syncer.dispatch = tt.dispatch
	if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 3 {
		t.Fatalf("the pass after the cancelled one pushed %d, want the 3 it had not reached", pushed)
	}
}

// Meter events go out without the SDK's own retries: the syncer must
// see the outcome of the one request it made.
func TestMeterEventBackendDoesNotRetry(t *testing.T) {
	b, ok := meterEventBackend().(*stripe.BackendImplementation)
	if !ok {
		t.Fatalf("backend is %T", meterEventBackend())
	}
	if b.MaxNetworkRetries != 0 {
		t.Fatalf("MaxNetworkRetries = %d, want 0", b.MaxNetworkRetries)
	}
}

// A 429 lock_timeout (no Stripe-Rate-Limited-Reason) is about one object:
// the same event is sent once more after a short wait; if the object is
// still held, that destination waits, nothing is spent, and other
// customers' rows still go in the same pass.
func TestMeteredSync_LockTimeoutHoldsOnlyItsDestination(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	licA, entA := seedMeteredLicense(t, tt.store, ctx, "ev_lock", "cus_lock_a")
	licB, entB := seedMeteredLicense(t, tt.store, ctx, "ev_lock", "cus_lock_b")
	locked := queueOne(t, tt, ctx, licA, entA)
	queueOne(t, tt, ctx, licA, entA)
	queueOne(t, tt, ctx, licB, entB)
	var keysA []string
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		if in.CustomerID == "cus_lock_a" {
			keysA = append(keysA, in.IdempotencyKey)
			return "", lockTimeoutErr()
		}
		return tt.dispatch(ctx, in)
	}
	if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 1 {
		t.Fatalf("pushed %d, want the other customer's row", pushed)
	}
	if len(keysA) != 2 || keysA[0] != keysA[1] {
		t.Fatalf("requests for the held customer: %v, want the first row sent twice with one key", keysA)
	}
	if !slices.Equal(tt.waits, []time.Duration{meteredLockTimeoutWait}) {
		t.Fatalf("waited %v, want %v once", tt.waits, meteredLockTimeoutWait)
	}
	if r := meteredRow(t, tt, ctx, locked); r.Attempts != 0 || r.NextAttemptAt == nil {
		t.Fatalf("locked row: attempts=%d next_attempt_at=%v; want 0, waiting", r.Attempts, r.NextAttemptAt)
	}
}

// A lock Stripe releases within the short wait does not hold the
// destination: the event is sent again and the rest of its rows follow
// in the same pass.
func TestMeteredSync_BriefLockTimeoutIsRetried(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_brief_lock", "cus_brief_lock")
	for range 3 {
		queueOne(t, tt, ctx, lic, ent)
	}
	requests := 0
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		if requests++; requests == 1 {
			return "", lockTimeoutErr()
		}
		return tt.dispatch(ctx, in)
	}
	if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 3 || requests != 4 {
		t.Fatalf("pushed %d in %d requests, want 3 in 4", pushed, requests)
	}
}

func lockTimeoutErr() error {
	e := &stripe.Error{HTTPStatusCode: http.StatusTooManyRequests, Code: stripe.ErrorCodeLockTimeout, Msg: "lock timeout"}
	e.SetLastResponse(&stripe.APIResponse{Header: http.Header{}})
	return e
}

// Writing the same refusal twice (the first write's answer lost, and the
// write retried) spends one attempt.
func TestRecordMeteredSyncFailureOncePerRefusal(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_once", "cus_once")
	id := queueOne(t, tt, ctx, lic, ent)
	r := meteredRow(t, tt, ctx, id)
	for range 2 {
		if err := tt.store.RecordMeteredSyncFailure(ctx, r.ID, r.Attempts, "refused", r); err != nil {
			t.Fatal(err)
		}
	}
	if got := meteredRow(t, tt, ctx, id).Attempts; got != r.Attempts+1 {
		t.Fatalf("attempts = %d, want %d", got, r.Attempts+1)
	}
}

// A row older than Stripe takes is stopped before any request, not
// retried ahead of younger rows until Stripe refuses it. One just past
// the limit by this clock is still sent, for Stripe to judge: this
// clock may be ahead of Stripe's. The fake Stripe here takes it, as
// Stripe does when its clock is behind; when it is not, Stripe refuses
// the row, which goes as any refusal.
func TestMeteredSync_TooOldForStripeIsStopped(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_expired", "cus_expired")
	expired, young := queueOne(t, tt, ctx, lic, ent), queueOne(t, tt, ctx, lic, ent)
	if _, err := tt.store.DB.NewRaw("UPDATE metered_events SET created_at = now() - interval '36 days' WHERE identifier = ?", expired).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := tt.store.DB.NewRaw("UPDATE metered_events SET created_at = now() - interval '35 days' - interval '30 minutes' WHERE identifier = ?", young).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 1 {
		t.Fatalf("pushed %d, want the row just past the limit by this clock", pushed)
	}
	for _, ev := range tt.captured {
		if ev.Identifier == expired {
			t.Fatal("the expired row was sent")
		}
	}
	r := meteredRow(t, tt, ctx, expired)
	if r.Synced || r.Attempts < tt.syncer.maxAttempts || !strings.Contains(r.LastError, "35 days") {
		t.Fatalf("expired row: synced=%v attempts=%d last_error=%q; want stopped, saying why", r.Synced, r.Attempts, r.LastError)
	}
	if !meteredRow(t, tt, ctx, young).Synced {
		t.Fatal("young row not sent")
	}
}

// A row that may have reached Stripe is pushed again with its key inside
// the resend window though it is now past 35 days: Stripe may have taken
// it before the limit and kept the answer for that key. Its first push
// went when it was 35 days old, as late as a row never sent still goes.
func TestMeteredSync_PossiblySentRowPastTheLimitKeepsItsKey(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_edge", "cus_edge")
	id := queueOne(t, tt, ctx, lic, ent)
	if _, err := tt.store.DB.NewRaw("UPDATE metered_events SET created_at = now() - interval '35 days 12 hours', unknown_since = now() - interval '12 hours' WHERE identifier = ?", id).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var keys []string
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		keys = append(keys, in.IdempotencyKey)
		return tt.dispatch(ctx, in)
	}
	if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 1 {
		t.Fatalf("pushed %d, want the possibly-sent row", pushed)
	}
	if len(keys) != 1 || keys[0] != id {
		t.Fatalf("keys = %v, want the row's own %q", keys, id)
	}
	if !meteredRow(t, tt, ctx, id).Synced {
		t.Fatal("row not marked synced")
	}
}

// A row marked synced keeps neither the possibly-sent mark written
// before its push nor the wait an earlier failure set.
func TestMeteredSync_SyncedRowKeepsNoRetryState(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_clean", "cus_clean")
	first, retried := queueOne(t, tt, ctx, lic, ent), queueOne(t, tt, ctx, lic, ent)
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		if in.Identifier == retried {
			return "", &stripe.Error{HTTPStatusCode: http.StatusBadGateway, Msg: "bad gateway"}
		}
		return tt.dispatch(ctx, in)
	}
	tt.syncer.RunOnce(ctx, 10)
	tt.makeDue(t, ctx)
	tt.syncer.dispatch = tt.dispatch
	tt.syncer.RunOnce(ctx, 10)
	for _, id := range []string{first, retried} {
		if r := meteredRow(t, tt, ctx, id); !r.Synced || r.UnknownSince != nil || r.NextAttemptAt != nil {
			t.Fatalf("%s: synced=%v unknown_since=%v next_attempt_at=%v; want synced, neither set", id, r.Synced, r.UnknownSince, r.NextAttemptAt)
		}
	}
}

// An answer whose body the SDK cannot read keeps its status where that
// decides what is done: a 429, with the scope Stripe-Rate-Limited-Reason
// gives; a 401, 402 or 403, the account refused and nothing recorded;
// and a 5xx, which moves the row to a new key. Any other status is left
// a plain error.
func TestStripeMeterEventDispatchReadsUnreadableAnswer(t *testing.T) {
	for _, tc := range []struct {
		status     int
		reason     string
		body       string
		wantStatus int // of the Stripe error made of it; 0: none
	}{
		{http.StatusTooManyRequests, "resource-specific", "", http.StatusTooManyRequests},
		{http.StatusTooManyRequests, "global-rate", "<html>Too Many Requests</html>", http.StatusTooManyRequests},
		{http.StatusInternalServerError, "", "", http.StatusInternalServerError},
		{http.StatusBadGateway, "", "<html>bad gateway</html>", http.StatusBadGateway},
		{http.StatusUnauthorized, "", "", http.StatusUnauthorized},
		{http.StatusPaymentRequired, "", "{\"error\":", http.StatusPaymentRequired},
		{http.StatusForbidden, "", "<html>forbidden</html>", http.StatusForbidden},
		{http.StatusNotFound, "", "<html>not found</html>", 0},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.reason != "" {
				w.Header().Set("Stripe-Rate-Limited-Reason", tc.reason)
			}
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}))
		prevBackend, prevKey := meterEventBackend, stripe.Key
		meterEventBackend = func() stripe.Backend { return newMeterEventBackend(stripe.String(srv.URL)) }
		stripe.Key = "sk_test_placeholder"
		_, err := stripeMeterEventDispatch(context.Background(), stripeMeterEvent{
			EventName: "ev", CustomerID: "cus", Quantity: 1, Identifier: "row-1", Timestamp: time.Now(), IdempotencyKey: "row-1",
		})
		meterEventBackend, stripe.Key = prevBackend, prevKey
		srv.Close()
		var se *stripe.Error
		got := 0
		if errors.As(err, &se) {
			got = se.HTTPStatusCode
		}
		var unknown *unknownOutcomeError
		if got != tc.wantStatus || errors.As(err, &unknown) {
			t.Errorf("%d: err %v, Stripe status %d; want %d", tc.status, err, got, tc.wantStatus)
			continue
		}
		if reason, limited := rateLimited(err); tc.wantStatus == http.StatusTooManyRequests && (!limited || reason != tc.reason) {
			t.Errorf("%d: rate limited %v (%q), want %q", tc.status, limited, reason, tc.reason)
		}
		if tc.wantStatus >= 500 && !serverError(err) {
			t.Errorf("%d: not read as a server error", tc.status)
		}
		if tc.wantStatus >= 401 && tc.wantStatus <= 403 && !accountRefused(err) {
			t.Errorf("%d: not read as the account refused", tc.status)
		}
	}
}

// A failure recorded after the row was marked synced (that write's
// answer lost) leaves the synced row as it is.
func TestMeteredFailureWritesSkipSyncedRows(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_done", "cus_done")
	id := queueOne(t, tt, ctx, lic, ent)
	r := meteredRow(t, tt, ctx, id)
	if err := tt.store.MarkMeteredSynced(ctx, r.ID, "ext"); err != nil {
		t.Fatal(err)
	}
	for _, write := range []func() error{
		func() error {
			return tt.store.RecordMeteredUnknown(ctx, r.ID, "lost", true, r.IdempotencyGen, meteredUnknownResendWindow-meteredLastRetryMargin)
		},
		func() error {
			return tt.store.RecordMeteredNotSent(ctx, r.ID, "lost", nil, meteredUnknownResendWindow-meteredLastRetryMargin)
		},
		func() error { return tt.store.RecordMeteredSyncFailure(ctx, r.ID, r.Attempts, "lost", nil) },
	} {
		if err := write(); err != nil {
			t.Fatal(err)
		}
	}
	got := meteredRow(t, tt, ctx, id)
	if !got.Synced || got.UnknownSince != nil || got.NextAttemptAt != nil || got.LastError != "" || got.Attempts != 0 || got.IdempotencyGen != 0 {
		t.Fatalf("synced row after failure writes: %+v", got)
	}
}

// The push goes with the idempotency key it is given.
func TestStripeMeterEventDispatchSendsIdempotencyKey(t *testing.T) {
	keys := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys <- r.Header.Get("Idempotency-Key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"billing.meter_event","identifier":"row-123"}`)
	}))
	defer srv.Close()
	prevBackend, prevKey := meterEventBackend, stripe.Key
	t.Cleanup(func() { meterEventBackend, stripe.Key = prevBackend, prevKey })
	meterEventBackend = func() stripe.Backend { return newMeterEventBackend(stripe.String(srv.URL)) }
	stripe.Key = "sk_test_placeholder"
	ext, err := stripeMeterEventDispatch(context.Background(), stripeMeterEvent{
		EventName: "ev", CustomerID: "cus", Quantity: 1, Identifier: "row-123", Timestamp: time.Now(),
		IdempotencyKey: "row-123-2",
	})
	if err != nil || ext != "row-123" {
		t.Fatalf("dispatch = %q, %v", ext, err)
	}
	if got := <-keys; got != "row-123-2" {
		t.Fatalf("Idempotency-Key = %q, want the one given", got)
	}
}

// Stripe refusing the idempotency key means a request with this row's
// identifier reached it before: the outcome is unknown, not a refusal
// of the row, no attempt is spent, and the key stays so the first
// request's answer can still be fetched; also for a row already marked
// possibly sent by an earlier push.
func TestMeteredSync_IdempotencyErrorIsUnknown(t *testing.T) {
	conflicts := map[string]func() *stripe.Error{
		"400 idempotency_error": func() *stripe.Error {
			return &stripe.Error{HTTPStatusCode: http.StatusBadRequest, Type: stripe.ErrorTypeIdempotency, Msg: "Keys for idempotent requests can only be used with the same parameters"}
		},
		"409 idempotency_error": func() *stripe.Error {
			return &stripe.Error{HTTPStatusCode: http.StatusConflict, Type: stripe.ErrorTypeIdempotency, Msg: "There is currently another in-progress request using this Idempotent Key"}
		},
		"409 idempotency_key_in_use": func() *stripe.Error {
			return &stripe.Error{HTTPStatusCode: http.StatusConflict, Type: stripe.ErrorTypeInvalidRequest, Code: stripe.ErrorCodeIdempotencyKeyInUse, Msg: "There is currently another in-progress request using this Idempotent Key"}
		},
	}
	for name, conflict := range conflicts {
		for _, markedBefore := range []bool{false, true} {
			tt, ctx := setupMeteredTest(t)
			lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_idem", "cus_idem")
			id := queueOne(t, tt, ctx, lic, ent)
			if markedBefore {
				if err := tt.store.MarkMeteredSending(ctx, id, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			tt.failNext = conflict()
			tt.syncer.RunOnce(ctx, 10)
			if r := meteredRow(t, tt, ctx, id); r.Attempts != 0 || r.UnknownSince == nil || r.IdempotencyGen != 0 {
				t.Errorf("%s, marked before %v: attempts=%d unknown_since=%v idempotency_gen=%d; want 0, set, 0", name, markedBefore, r.Attempts, r.UnknownSince, r.IdempotencyGen)
			}
		}
	}
}

// The idempotency key: a lost answer is asked for again with the same
// key (Stripe replays it); after a 5xx, which Stripe would replay too,
// the row moves to a new key, the identifier staying the same.
func TestMeteredSync_IdempotencyKeyMovesOnlyAfterA5xx(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_keys", "cus_keys")
	id := queueOne(t, tt, ctx, lic, ent)
	var keys, idents []string
	answers := []error{
		&url.Error{Op: "Post", URL: "https://api.stripe.com", Err: errors.New("connection reset by peer")},
		&stripe.Error{HTTPStatusCode: http.StatusInternalServerError, Msg: "internal"},
		nil,
	}
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		keys, idents = append(keys, in.IdempotencyKey), append(idents, in.Identifier)
		err := answers[0]
		answers = answers[1:]
		if err != nil {
			return "", err
		}
		return tt.dispatch(ctx, in)
	}
	for range 3 {
		tt.makeDue(t, ctx)
		tt.syncer.RunOnce(ctx, 10)
	}
	want := []string{id, id, id + "-1"}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Fatalf("idempotency keys %v, want %v", keys, want)
	}
	for _, got := range idents {
		if got != id {
			t.Fatalf("identifiers %v, want %s every time", idents, id)
		}
	}
	if !meteredRow(t, tt, ctx, id).Synced {
		t.Fatal("row not synced once Stripe took it")
	}
}

// A refusal for a row an earlier push may have landed (after a 5xx, sent
// again with a new key) may be Stripe's for an identifier it already
// has: unknown, not the row refused, and no attempt spent.
func TestMeteredSync_RefusalAfterPossibleSendIsUnknown(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_dup", "cus_dup")
	id := queueOne(t, tt, ctx, lic, ent)
	tt.failNext = &stripe.Error{HTTPStatusCode: http.StatusInternalServerError, Msg: "internal"}
	tt.syncer.RunOnce(ctx, 10)
	tt.makeDue(t, ctx)
	tt.failNext = &stripe.Error{HTTPStatusCode: http.StatusBadRequest, Msg: "An event with this identifier already exists"}
	tt.syncer.RunOnce(ctx, 10)
	if r := meteredRow(t, tt, ctx, id); r.Attempts != 0 || r.UnknownSince == nil || r.IdempotencyGen != 2 {
		t.Fatalf("attempts=%d unknown_since=%v idempotency_gen=%d; want 0, set, 2 (moved after the 500 and the refusal)", r.Attempts, r.UnknownSince, r.IdempotencyGen)
	}
}

// Refusals of rows that may have been sent before (all recent rows after
// the upgrade) are about those rows alone: a run of them does not end
// the pass, and other customers' rows behind them still go.
func TestMeteredSync_RefusalsOfPossiblySentRowsDoNotEndThePass(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	licA, entA := seedMeteredLicense(t, tt.store, ctx, "ev_gone", "cus_gone")
	licB, entB := seedMeteredLicense(t, tt.store, ctx, "ev_fine", "cus_fine")
	for range meteredFailuresEndPass + 2 {
		queueOne(t, tt, ctx, licA, entA)
	}
	for range 3 {
		queueOne(t, tt, ctx, licB, entB)
	}
	if _, err := tt.store.DB.NewRaw("UPDATE metered_events SET created_at = now() - interval '2 hours', unknown_since = now() - interval '1 hour' WHERE synced = false").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		if in.CustomerID == "cus_gone" {
			return "", &stripe.Error{HTTPStatusCode: http.StatusBadRequest, Msg: "No such customer"}
		}
		return tt.dispatch(ctx, in)
	}
	if pushed := tt.syncer.RunOnce(ctx, 5); pushed != 3 {
		t.Fatalf("pushed %d, want the other customer's 3 rows in the same pass", pushed)
	}
}

// Stripe refusing the event because it has the row's identifier already
// means an earlier push landed: the row is synced, not held for a check,
// whether the refusal came straight or for a try net/http made again.
// The same code for another field is not taken for it.
func TestMeteredSync_IdentifierStripeHasIsSynced(t *testing.T) {
	taken := func(code stripe.ErrorCode, param string) func(string) error {
		return func(string) error {
			return &stripe.Error{HTTPStatusCode: http.StatusBadRequest, Type: stripe.ErrorTypeInvalidRequest,
				Code: code, Param: param, Msg: "already exists"}
		}
	}
	// As Stripe answers it (test mode, API 2025-08-27.basil): no code, no
	// param, the identifier named in the message.
	stripeSays := func(of func(id string) string) func(string) error {
		return func(id string) error {
			return &stripe.Error{HTTPStatusCode: http.StatusBadRequest, Type: stripe.ErrorTypeInvalidRequest,
				Msg: "An event already exists with identifier " + of(id) + "."}
		}
	}
	this := func(id string) string { return id }
	const duplicate = stripe.ErrorCode("duplicate_meter_event")
	for name, tc := range map[string]struct {
		err        func(id string) error
		legacy     bool // left unmarked by an earlier version, as the migration finds it
		wantSynced bool
	}{
		"stripe's answer":               {stripeSays(this), false, true},
		"stripe's answer, upgrade":      {stripeSays(this), true, true},
		"stripe's answer, after resend": {func(id string) error { return &unknownOutcomeError{err: stripeSays(this)(id)} }, false, true},
		"another identifier":            {stripeSays(func(id string) string { return id + "0" }), false, false},
		"identifier":                    {taken(stripe.ErrorCodeResourceAlreadyExists, "identifier"), false, true},
		"identifier, after resend": {func(id string) error {
			return &unknownOutcomeError{err: taken(stripe.ErrorCodeResourceAlreadyExists, "identifier")(id)}
		}, false, true},
		"duplicate_meter_event":          {taken(duplicate, ""), false, true},
		"duplicate_meter_event, upgrade": {taken(duplicate, ""), true, true},
		"another field":                  {taken(stripe.ErrorCodeResourceAlreadyExists, "event_name"), false, false},
	} {
		tt, ctx := setupMeteredTest(t)
		lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_taken", "cus_taken")
		id := queueOne(t, tt, ctx, lic, ent)
		if tc.legacy {
			// Sent by the earlier version an hour ago, its answer lost:
			// resent here with a key that version never used.
			if _, err := tt.store.DB.NewRaw("UPDATE metered_events SET unknown_since = 'epoch', created_at = now() - interval '1 hour' WHERE identifier = ?", id).Exec(ctx); err != nil {
				t.Fatal(err)
			}
		}
		tt.syncer.dispatch = func(context.Context, stripeMeterEvent) (string, error) { return "", tc.err(id) }
		tt.syncer.RunOnce(ctx, 10)
		if r := meteredRow(t, tt, ctx, id); r.Synced != tc.wantSynced {
			t.Errorf("%s: synced = %v, want %v (last_error %q)", name, r.Synced, tc.wantSynced, r.LastError)
		}
	}
}

// A refusal Stripe may keep for the key moves the row to a new one, so a
// fix of its cause is not met by the old refusal replayed.
func TestMeteredSync_RefusalMovesTheIdempotencyKey(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_fix", "cus_fix")
	id := queueOne(t, tt, ctx, lic, ent)
	var keys []string
	refuse := true
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		keys = append(keys, in.IdempotencyKey)
		if refuse {
			refuse = false
			return "", &stripe.Error{HTTPStatusCode: http.StatusBadRequest, Msg: "No such customer"}
		}
		return tt.dispatch(ctx, in)
	}
	tt.syncer.RunOnce(ctx, 10)
	tt.makeDue(t, ctx)
	tt.syncer.RunOnce(ctx, 10)
	if strings.Join(keys, ",") != id+","+id+"-1" {
		t.Fatalf("idempotency keys %v, want %s then %s-1", keys, id, id)
	}
	if r := meteredRow(t, tt, ctx, id); !r.Synced {
		t.Fatal("row not synced once its cause was fixed")
	}
}

// oldMeteredBilling is MeteredBilling as v0.1.22 has it, on the table
// name it used: what a replica still running it reads and writes during
// a rolling upgrade.
type oldMeteredBilling struct {
	bun.BaseModel        `bun:"table:metered_billing"`
	ID                   string     `bun:",pk"`
	LicenseID            string     `bun:",notnull"`
	Feature              string     `bun:",notnull"`
	Quantity             int64      `bun:",notnull"`
	PeriodKey            string     `bun:",notnull"`
	Identifier           string     `bun:",notnull,default:''"`
	StripeMeterEventName string     `bun:",notnull,default:''"`
	StripeCustomerID     string     `bun:",notnull,default:''"`
	Synced               bool       `bun:",notnull,default:false"`
	SyncedAt             *time.Time ``
	ExternalID           string     ``
	Attempts             int        `bun:",notnull,default:0"`
	LastError            string     `bun:",notnull,default:''"`
	CreatedAt            time.Time  `bun:",nullzero,default:now()"`
}

// After the migration, a replica still on the previous version records
// usage as before, but finds nothing to push: only this version sends,
// and it sends what the old one recorded.
func TestMeteredSync_PreviousVersionCannotSendAfterMigration(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_old_replica", "cus_old_replica")
	queueOne(t, tt, ctx, lic, ent)
	oldID := uuid.NewString()
	old := &oldMeteredBilling{ID: oldID, LicenseID: lic.ID, Feature: ent.Feature, Quantity: 3,
		PeriodKey: "2026-12", Identifier: oldID, StripeMeterEventName: "ev_old_replica", StripeCustomerID: "cus_old_replica"}
	if _, err := tt.store.DB.NewInsert().Model(old).Exec(ctx); err != nil {
		t.Fatalf("previous version recording usage: %v", err)
	}
	// Its sync fails, saying why, rather than finding nothing to push.
	var due []*oldMeteredBilling
	if err := tt.store.DB.NewSelect().Model(&due).Where("synced = false AND attempts < ?", 8).Scan(ctx); err == nil || !strings.Contains(err.Error(), "cannot send it") {
		t.Fatalf("previous version listing: %d rows, err %v; want the error saying why", len(due), err)
	}
	if _, err := tt.store.DB.NewUpdate().Model((*oldMeteredBilling)(nil)).Set("synced = true").Where("id = ?", old.ID).Exec(ctx); err == nil {
		t.Fatal("previous version marked a row synced")
	}
	if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 2 {
		t.Fatalf("pushed %d, want this version's row and the one the previous version recorded", pushed)
	}
	seen, err := tt.store.DB.NewSelect().Model((*oldMeteredBilling)(nil)).Where("id = ?", old.ID).Count(ctx)
	if err != nil || seen != 1 {
		t.Fatalf("previous version sees its synced row %d times (%v), want 1", seen, err)
	}
}

// A row that may be in Stripe goes only before its resend deadline, checked
// right before each request and set on it: here the window closes while a
// lock_timeout is waited out, and the second request is not made.
func TestMeteredSync_ResendDeadlineCheckedBeforeEachRequest(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_deadline", "cus_deadline")
	id := queueOne(t, tt, ctx, lic, ent)
	const left = 2 * time.Second
	if _, err := tt.store.DB.NewRaw("UPDATE metered_events SET created_at = now() - ?::interval, unknown_since = now() - ?::interval WHERE identifier = ?",
		"23 hours", fmt.Sprintf("%d seconds", int((meteredUnknownResendWindow-left).Seconds())), id).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var deadlines []time.Time
	tt.syncer.dispatch = func(ctx context.Context, in stripeMeterEvent) (string, error) {
		d, ok := ctx.Deadline()
		if !ok {
			t.Error("request has no deadline")
		}
		deadlines = append(deadlines, d)
		return "", lockTimeoutErr()
	}
	tt.syncer.wait = func(ctx context.Context, d time.Duration) bool {
		time.Sleep(left + 500*time.Millisecond)
		return true
	}
	if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 0 {
		t.Fatalf("pushed %d, want 0", pushed)
	}
	if len(deadlines) != 1 {
		t.Fatalf("%d requests, want 1: none after the window closed", len(deadlines))
	}
	if time.Until(deadlines[0]) > 0 {
		t.Fatalf("request deadline %v is after the window closed", deadlines[0])
	}
	r := meteredRow(t, tt, ctx, id)
	if r.Synced || r.Attempts < tt.syncer.maxAttempts || !strings.HasPrefix(r.LastError, "not resent:") {
		t.Fatalf("row: synced=%v attempts=%d last_error=%q; want stopped as not resent", r.Synced, r.Attempts, r.LastError)
	}
}

// An admin's pass sends rows still waiting out a failure; the scheduled
// pass leaves them. The attempts ceiling holds for both.
func TestMeteredSync_RunNowSendsWaitingRows(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_now", "cus_now")
	waiting, spent := queueOne(t, tt, ctx, lic, ent), queueOne(t, tt, ctx, lic, ent)
	if _, err := tt.store.DB.NewRaw("UPDATE metered_events SET next_attempt_at = now() + interval '1 hour' WHERE identifier IN (?, ?)", waiting, spent).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := tt.store.DB.NewRaw("UPDATE metered_events SET attempts = ? WHERE identifier = ?", tt.syncer.maxAttempts, spent).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if pushed := tt.syncer.RunOnce(ctx, 10); pushed != 0 {
		t.Fatalf("scheduled pass pushed %d, want 0: both rows are waiting", pushed)
	}
	pushed, ran, err := tt.syncer.TryRunNow(ctx, 10)
	if err != nil || !ran || pushed != 1 {
		t.Fatalf("TryRunNow = %d, %v, %v; want 1 pushed", pushed, ran, err)
	}
	if !meteredRow(t, tt, ctx, waiting).Synced || meteredRow(t, tt, ctx, spent).Synced {
		t.Fatal("want the waiting row sent and the one at the attempts ceiling left")
	}
}

// A possibly-sent row failing again close to the end of its resend window
// is due again before the window closes, not after it: the wait it would
// otherwise get would leave it only to be stopped. That holds whether
// the failure leaves it possibly sent again (a 500) or Stripe did not get
// it (the key refused). A row marked 'epoch' by the migration counts from
// created_at, and still waits.
func TestMeteredSync_UnknownWaitEndsInsideResendWindow(t *testing.T) {
	failures := map[string]error{
		"500": &stripe.Error{HTTPStatusCode: http.StatusInternalServerError, Msg: "internal"},
		"401": &stripe.Error{HTTPStatusCode: http.StatusUnauthorized, Msg: "invalid key"},
	}
	for markName, mark := range map[string]string{
		"marked by a push": "now() - interval '22 hours 57 minutes'",
		"marked epoch":     "'epoch'",
	} {
		for failName, failure := range failures {
			t.Run(markName+", "+failName, func(t *testing.T) {
				tt, ctx := setupMeteredTest(t)
				lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_last_chance", "cus_last_chance")
				id := queueOne(t, tt, ctx, lic, ent)
				// Three minutes left of the resend window: inside the
				// margin, so even a 5-minute wait would overrun it.
				if _, err := tt.store.DB.NewRaw("UPDATE metered_events SET created_at = now() - interval '22 hours 57 minutes', unknown_since = "+mark+" WHERE identifier = ?", id).Exec(ctx); err != nil {
					t.Fatal(err)
				}
				tt.syncer.dispatch = func(context.Context, stripeMeterEvent) (string, error) { return "", failure }
				tt.syncer.RunOnce(ctx, 10)
				r := meteredRow(t, tt, ctx, id)
				if r.NextAttemptAt == nil || r.UnknownSince == nil {
					t.Fatalf("next_attempt_at=%v unknown_since=%v; want waiting, still possibly sent", r.NextAttemptAt, r.UnknownSince)
				}
				if deadline := resendDeadline(r); !r.NextAttemptAt.Before(deadline) {
					t.Fatalf("next_attempt_at %v is not before the resend deadline %v", r.NextAttemptAt, deadline)
				}
			})
		}
	}
	// Further from the end, the wait is the usual one, up to the last
	// pass inside the window.
	for failName, failure := range failures {
		t.Run("22h30m, "+failName, func(t *testing.T) {
			tt, ctx := setupMeteredTest(t)
			lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_last_chance", "cus_last_chance")
			id := queueOne(t, tt, ctx, lic, ent)
			if _, err := tt.store.DB.NewRaw("UPDATE metered_events SET created_at = now() - interval '22 hours 30 minutes', unknown_since = 'epoch' WHERE identifier = ?", id).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			tt.syncer.dispatch = func(context.Context, stripeMeterEvent) (string, error) { return "", failure }
			tt.syncer.RunOnce(ctx, 10)
			r := meteredRow(t, tt, ctx, id)
			lastDue := possiblySentSince(r).Add(meteredUnknownResendWindow - meteredLastRetryMargin)
			if r.NextAttemptAt == nil || r.NextAttemptAt.After(lastDue.Add(time.Second)) || r.NextAttemptAt.Before(time.Now().Add(4*time.Minute)) {
				t.Fatalf("next_attempt_at %v, want a wait of at least 5 minutes and by %v", r.NextAttemptAt, lastDue)
			}
		})
	}
}

// A row from before the migration (marked 'epoch'), past its resend
// window, that has nowhere to go (the license has no Stripe customer) is
// drained as before, not stopped as possibly sent: nothing was pushed.
func TestMeteredSync_EpochRowWithNoCustomerIsDrained(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_nowhere", "cus_nowhere")
	id := queueOne(t, tt, ctx, lic, ent)
	if _, err := tt.store.DB.NewRaw("UPDATE metered_events SET created_at = now() - interval '2 days', unknown_since = 'epoch', stripe_customer_id = '' WHERE identifier = ?", id).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := tt.store.DB.NewRaw("UPDATE licenses SET stripe_customer_id = '' WHERE id = ?", lic.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	tt.syncer.RunOnce(ctx, 10)
	if len(tt.captured) != 0 {
		t.Fatalf("sent %v, want nothing", tt.captured)
	}
	if r := meteredRow(t, tt, ctx, id); !r.Synced || r.ExternalID != "no_stripe_customer" {
		t.Fatalf("synced=%v external_id=%q last_error=%q; want drained as no_stripe_customer", r.Synced, r.ExternalID, r.LastError)
	}
}

// Writing the same unknown outcome again (the first write's answer lost)
// lands on the same next key, not one further.
func TestRecordMeteredUnknownTwiceKeepsOneNewKey(t *testing.T) {
	tt, ctx := setupMeteredTest(t)
	lic, ent := seedMeteredLicense(t, tt.store, ctx, "ev_twice", "cus_twice")
	id := queueOne(t, tt, ctx, lic, ent)
	r := meteredRow(t, tt, ctx, id)
	for range 2 {
		if err := tt.store.RecordMeteredUnknown(ctx, r.ID, "500", true, r.IdempotencyGen, meteredUnknownResendWindow-meteredLastRetryMargin); err != nil {
			t.Fatal(err)
		}
	}
	if got := meteredRow(t, tt, ctx, id).IdempotencyGen; got != r.IdempotencyGen+1 {
		t.Fatalf("idempotency_gen = %d, want %d", got, r.IdempotencyGen+1)
	}
}

// A push net/http sent again (a reused connection dropped before the
// answer) may have landed the first time: whatever the last try is
// answered, the outcome is unknown, not a refusal of the row.
func TestStripeMeterEventDispatchSentAgainIsUnknown(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch calls.Add(1) {
		case 1:
			_, _ = io.WriteString(w, `{"object":"billing.meter_event","identifier":"row-1"}`)
		case 2:
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"Invalid request.","type":"invalid_request_error"}}`)
		}
	}))
	defer srv.Close()
	prevBackend, prevKey := meterEventBackend, stripe.Key
	backend := newMeterEventBackend(stripe.String(srv.URL))
	meterEventBackend = func() stripe.Backend { return backend }
	stripe.Key = "sk_test_placeholder"
	defer func() { meterEventBackend, stripe.Key = prevBackend, prevKey }()
	ev := stripeMeterEvent{EventName: "ev", CustomerID: "cus", Quantity: 1, Identifier: "row-1", Timestamp: time.Now(), IdempotencyKey: "row-1"}
	if _, err := stripeMeterEventDispatch(context.Background(), ev); err != nil {
		t.Fatalf("first push: %v", err)
	}
	_, err := stripeMeterEventDispatch(context.Background(), ev)
	if calls.Load() != 3 {
		t.Fatalf("%d requests, want the second push sent again by net/http", calls.Load())
	}
	var unknown *unknownOutcomeError
	if !errors.As(err, &unknown) {
		t.Fatalf("err %v (%T), want an unknown outcome", err, err)
	}
}

// The answer Stripe gave in test mode (API 2025-08-27.basil) for an
// identifier it already had, as the SDK reads it off the wire: taken for
// that identifier, and for no other.
func TestStripeMeterEventDispatchReadsIdentifierTaken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"An event already exists with identifier row-1.","request_log_url":"https://dashboard.stripe.com/test/logs","type":"invalid_request_error"}}`)
	}))
	defer srv.Close()
	prevBackend, prevKey := meterEventBackend, stripe.Key
	meterEventBackend = func() stripe.Backend { return newMeterEventBackend(stripe.String(srv.URL)) }
	stripe.Key = "sk_test_placeholder"
	defer func() { meterEventBackend, stripe.Key = prevBackend, prevKey }()
	_, err := stripeMeterEventDispatch(context.Background(), stripeMeterEvent{
		EventName: "ev", CustomerID: "cus", Quantity: 1, Identifier: "row-1", Timestamp: time.Now(), IdempotencyKey: "row-1-1",
	})
	if !identifierTaken(err, "row-1") {
		t.Fatalf("err %v: not read as identifier row-1 taken", err)
	}
	if identifierTaken(err, "row-") || identifierTaken(err, "row-10") {
		t.Fatal("read as taken for another identifier")
	}
}
