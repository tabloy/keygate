package payment

import (
	"testing"

	"github.com/tabloy/keygate/internal/model"
)

func TestPlanCancelURL(t *testing.T) {
	h := &StripeHandler{BaseURL: "https://keygate.example"}
	if got := h.planCancelURL(&model.Plan{}); got != "https://keygate.example/portal" {
		t.Errorf("default: got %q", got)
	}
	want := "https://shop.example/pricing?plan=pro"
	if got := h.planCancelURL(&model.Plan{CancelURL: want}); got != want {
		t.Errorf("plan's own: got %q want %q", got, want)
	}
}
