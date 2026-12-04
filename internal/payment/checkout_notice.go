package payment

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/stripe/stripe-go/v82"
	"github.com/stripe/stripe-go/v82/checkout/session"

	"github.com/tabloy/keygate/internal/store"
)

// newCheckoutSession creates a Checkout session carrying the operator's
// customer email notice (Settings → Emails) beside the pay button, so a
// buyer is told at the point of sale that they may get emails. With no
// notice set the session is exactly what it was before. If Stripe
// refuses the session because of the notice, it is created once more
// without it: a purchase is never blocked by the notice.
func newCheckoutSession(ctx context.Context, s *store.Store, params *stripe.CheckoutSessionParams) (*stripe.CheckoutSession, error) {
	notice := ""
	if s != nil {
		notice, _ = s.GetSetting(ctx, "customer_email_notice")
		notice = strings.TrimSpace(notice)
	}
	if notice == "" {
		return session.New(params)
	}
	params.CustomText = &stripe.CheckoutSessionCustomTextParams{
		Submit: &stripe.CheckoutSessionCustomTextSubmitParams{Message: stripe.String(notice)},
	}
	sess, err := session.New(params)
	var se *stripe.Error
	if err != nil && errors.As(err, &se) && se.Type == stripe.ErrorTypeInvalidRequest {
		slog.Warn("stripe: checkout refused the customer email notice; creating it without", "error", err)
		params.CustomText = nil
		return session.New(params)
	}
	return sess, err
}
