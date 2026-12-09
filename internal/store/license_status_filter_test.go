package store_test

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
)

// "current" leaves out the licenses that have ended; no filter lists
// every status, and one status lists only that one.
func TestLicenseListCurrentStatusFilter(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	ctx := context.Background()
	product := &model.Product{Name: "Filter", Slug: "filter-" + time.Now().Format("150405.000000000"), Type: "desktop"}
	if err := s.CreateProduct(ctx, product); err != nil {
		t.Fatal(err)
	}
	plan := &model.Plan{ProductID: product.ID, Name: "Pro", Slug: "pro", LicenseType: "perpetual", LicenseModel: "standard", MaxActivations: 1, Active: true}
	if err := s.CreatePlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	statuses := []string{model.StatusActive, model.StatusTrialing, model.StatusPastDue, model.StatusSuspended,
		model.StatusExpired, model.StatusCanceled, model.StatusRevoked}
	for _, st := range statuses {
		key, err := s.NewLicenseKey(ctx, product.ID)
		if err != nil {
			t.Fatal(err)
		}
		lic := &model.License{ProductID: product.ID, PlanID: plan.ID, LicenseKey: key, Status: model.StatusActive, Email: st + "@example.com"}
		if err := s.CreateLicense(ctx, lic); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.NewRaw("UPDATE licenses SET status = ? WHERE id = ?", st, lic.ID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	list := func(status string) []string {
		t.Helper()
		lics, total, err := s.ListLicenses(ctx, store.LicenseListFilter{ProductID: product.ID, Status: status, Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, 0, len(lics))
		for _, l := range lics {
			out = append(out, l.Status)
		}
		if total != len(out) {
			t.Fatalf("%q: total %d, listed %d", status, total, len(out))
		}
		sort.Strings(out)
		return out
	}
	if got := list(model.StatusFilterCurrent); len(got) != 4 || got[0] != "active" || got[1] != "past_due" || got[2] != "suspended" || got[3] != "trialing" {
		t.Fatalf("current: %v", got)
	}
	if got := list(""); len(got) != len(statuses) {
		t.Fatalf("every status: %v", got)
	}
	if got := list(model.StatusRevoked); len(got) != 1 || got[0] != "revoked" {
		t.Fatalf("revoked: %v", got)
	}
	exported, err := s.ExportLicenses(ctx, product.ID, model.StatusFilterCurrent)
	if err != nil || len(exported) != 4 {
		t.Fatalf("export current: %d %v", len(exported), err)
	}
}
