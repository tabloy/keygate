package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestValidateCancelURL(t *testing.T) {
	for _, ok := range []string{"", "https://shop.example/pricing", "http://localhost:3000/buy?plan=pro#top"} {
		if err := validateCancelURL(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"/pricing", "shop.example/pricing", "https://", "https://:443/x",
		"javascript:alert(1)", "ftp://shop.example", "https://shop.example/a b",
		"https://shop.example/" + strings.Repeat("a", maxCancelURLLen),
	} {
		if validateCancelURL(bad) == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// cancel_url survives create and update, an unrelated edit leaves it
// alone, an empty value clears it and a bad one is refused.
func TestPlanCancelURLRoundTrip(t *testing.T) {
	f := newAPIFixture(t)
	h := &AdminHandler{Store: f.s}
	body := `{"product_id":"` + f.prodA.ID + `","name":"Cancel","license_type":"perpetual",` +
		`"slug":"cancel-` + f.suffix + `","cancel_url":" https://shop.example/pricing "}`
	status, out := f.call(h.CreatePlan, http.MethodPost, "/admin/plans", body, nil)
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("create: %d %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	id, _ := data["id"].(string)

	update := func(body string, wantStatus int, want string) {
		t.Helper()
		status, out := f.call(h.UpdatePlan, http.MethodPut, "/admin/plans/"+id, body, nil, gin.Param{Key: "id", Value: id})
		if status != wantStatus {
			t.Fatalf("update %s: %d %v", body, status, out)
		}
		p, err := f.s.FindPlanByID(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if p.CancelURL != want {
			t.Errorf("after %s: cancel_url = %q, want %q", body, p.CancelURL, want)
		}
	}
	update(`{"name":"Renamed"}`, http.StatusOK, "https://shop.example/pricing")
	update(`{"cancel_url":"/pricing"}`, http.StatusBadRequest, "https://shop.example/pricing")
	update(`{"cancel_url":"https://other.example/buy"}`, http.StatusOK, "https://other.example/buy")
	update(`{"cancel_url":""}`, http.StatusOK, "")
}
