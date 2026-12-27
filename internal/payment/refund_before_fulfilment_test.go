package payment

import (
	"fmt"
	"testing"

	"github.com/tabloy/keygate/internal/model"
)

// The refunded buyer already holds another license under the same Stripe
// customer: the charge leads to that one, which did not come from it.
// The refund must still be remembered for the pending sale.
func TestRefundBeforeFulfilment_CustomerHoldsAnotherLicense(t *testing.T) {
	s, ctx := openStore(t)
	defer s.Close()
	plan := seedPlan(t, s, ctx, "refother", "perpetual")
	h := &StripeHandler{Store: s}
	email, cus, pi := "refother-"+plan.Slug+"@example.com", "cus_refother_"+plan.Slug, "pi_refother_"+plan.Slug
	other := &model.License{
		ProductID: plan.ProductID, PlanID: plan.ID, Email: email, LicenseKey: "KEY-" + plan.Slug,
		PaymentProvider: "stripe", StripeCustomerID: cus, StripePaymentIntentID: "pi_first_" + plan.Slug,
		Status: model.StatusActive, Quantity: 1,
	}
	if err := s.CreateLicenseWithSubscription(ctx, other, plan); err != nil {
		t.Fatal(err)
	}
	if err := h.onChargeRefunded(ctx, fmt.Appendf(nil, `{"id":"ch_refother","customer":%q,"payment_intent":%q,"refunded":true}`, cus, pi)); err != nil {
		t.Fatal(err)
	}
	meta := map[string]string{"plan_id": plan.ID, "session_id": "cs_refother_" + plan.Slug}
	if ok, err := h.fulfillCheckout(ctx, email, "", "", pi, meta, "sync"); err != nil || !ok {
		t.Fatalf("fulfil: %v %v", ok, err)
	}
	lics, err := s.ListLicensesByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	if len(lics) != 1 || lics[0].ID != other.ID || lics[0].Status != model.StatusActive {
		t.Fatalf("got %d licenses, want only the earlier one, still active", len(lics))
	}
}

// The process stops after the refunded sale is refused but before its
// session is marked done. The claim goes stale and is taken over: the
// sale must be refused again.
func TestRefundBeforeFulfilment_StaleClaimTakenOver(t *testing.T) {
	s, ctx := openStore(t)
	defer s.Close()
	plan := seedPlan(t, s, ctx, "refstale", "perpetual")
	h := &StripeHandler{Store: s}
	email, pi, sess := "refstale-"+plan.Slug+"@example.com", "pi_refstale_"+plan.Slug, "cs_refstale_"+plan.Slug
	meta := map[string]string{"plan_id": plan.ID, "session_id": sess}
	if err := h.onChargeRefunded(ctx, fmt.Appendf(nil, `{"id":"ch_refstale","payment_intent":%q,"refunded":true}`, pi)); err != nil {
		t.Fatal(err)
	}
	if ok, err := h.fulfillCheckout(ctx, email, "", "", pi, meta, "webhook"); err != nil || !ok {
		t.Fatalf("first: %v %v", ok, err)
	}
	// Put the in-flight marker back, as a crash would have left it.
	if _, err := s.ClaimProcessedEvent(ctx, sessionClaimProvider, sess); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.NewUpdate().TableExpr("processed_events").
		Set("created_at = now() - make_interval(secs => ?)", int(staleClaimAge.Seconds())+60).
		Where("provider = ? AND event_id = ?", sessionClaimProvider, sess).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := h.fulfillCheckout(ctx, email, "", "", pi, meta, "sync"); err != nil || !ok {
		t.Fatalf("retry: %v %v", ok, err)
	}
	lics, err := s.ListLicensesByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	if len(lics) != 0 {
		t.Fatalf("a refunded purchase got %d licenses, want 0", len(lics))
	}
}
