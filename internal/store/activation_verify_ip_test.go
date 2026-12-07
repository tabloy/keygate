package store_test

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
)

func TestRecordActivationVerification_TransitionsAndEmptyIP(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	ctx := context.Background()

	lic := activationLicense(t, s, ctx, 2)
	act := &model.Activation{
		LicenseID:      lic.ID,
		Identifier:     "device-1",
		IdentifierType: "device",
		IPAddress:      "198.51.100.10",
		LastVerifiedIP: "198.51.100.10",
	}
	if err := s.ActivateWithinLimit(ctx, act, 2); err != nil {
		t.Fatalf("activate: %v", err)
	}

	// Same IP: updates last_verified, no change.
	before := act.LastVerified
	time.Sleep(10 * time.Millisecond)
	res, err := s.RecordActivationVerification(ctx, act.ID, "198.51.100.10")
	if err != nil {
		t.Fatalf("same-IP verify: %v", err)
	}
	if res.IPChanged {
		t.Fatalf("same-IP verify reported IPChanged=true (%+v)", res)
	}
	got, err := s.FindActivationByID(ctx, act.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !got.LastVerified.After(before) {
		t.Errorf("last_verified did not advance: before=%v after=%v", before, got.LastVerified)
	}
	if got.LastVerifiedIP != "198.51.100.10" {
		t.Errorf("last_verified_ip = %q, want 198.51.100.10", got.LastVerifiedIP)
	}

	// First IP change: 198.51.100.10 -> 203.0.113.20.
	res, err = s.RecordActivationVerification(ctx, act.ID, "203.0.113.20")
	if err != nil {
		t.Fatalf("new-IP verify: %v", err)
	}
	if !res.IPChanged || res.PreviousIP != "198.51.100.10" || res.NewIP != "203.0.113.20" {
		t.Fatalf("new-IP result = %+v, want IPChanged=true 198.51.100.10 -> 203.0.113.20", res)
	}

	// Repeat from new IP: no change.
	res, err = s.RecordActivationVerification(ctx, act.ID, "203.0.113.20")
	if err != nil {
		t.Fatalf("repeat new-IP verify: %v", err)
	}
	if res.IPChanged {
		t.Fatalf("repeat new-IP verify reported IPChanged=true (%+v)", res)
	}

	// Return to previously used IP: 203.0.113.20 -> 198.51.100.10.
	res, err = s.RecordActivationVerification(ctx, act.ID, "198.51.100.10")
	if err != nil {
		t.Fatalf("return-IP verify: %v", err)
	}
	if !res.IPChanged || res.PreviousIP != "203.0.113.20" || res.NewIP != "198.51.100.10" {
		t.Fatalf("return-IP result = %+v, want IPChanged=true 203.0.113.20 -> 198.51.100.10", res)
	}

	// Empty incoming IP: must not clobber last_verified_ip or signal a change.
	res, err = s.RecordActivationVerification(ctx, act.ID, "")
	if err != nil {
		t.Fatalf("empty-IP verify: %v", err)
	}
	if res.IPChanged {
		t.Fatalf("empty-IP verify reported IPChanged=true (%+v)", res)
	}
	got, err = s.FindActivationByID(ctx, act.ID)
	if err != nil {
		t.Fatalf("reload after empty IP: %v", err)
	}
	if got.LastVerifiedIP != "198.51.100.10" {
		t.Errorf("empty IP overwrote last_verified_ip: got %q, want 198.51.100.10", got.LastVerifiedIP)
	}

	// Legacy/unbackfilled row (ip_address set, last_verified_ip empty):
	// falls back to ip_address as the baseline.
	legacy := &model.Activation{
		LicenseID:      lic.ID,
		Identifier:     "device-legacy",
		IdentifierType: "device",
		IPAddress:      "192.0.2.5",
	}
	if err := s.CreateActivation(ctx, legacy); err != nil {
		t.Fatalf("create legacy: %v", err)
	}
	res, err = s.RecordActivationVerification(ctx, legacy.ID, "192.0.2.9")
	if err != nil {
		t.Fatalf("legacy different-IP verify: %v", err)
	}
	if !res.IPChanged || res.PreviousIP != "192.0.2.5" || res.NewIP != "192.0.2.9" {
		t.Fatalf("legacy different-IP = %+v, want IPChanged=true 192.0.2.5 -> 192.0.2.9", res)
	}

	// Row with neither ip_address nor last_verified_ip: records initial IP without change event.
	blank := &model.Activation{
		LicenseID:      lic.ID,
		Identifier:     "device-blank",
		IdentifierType: "device",
	}
	if err := s.CreateActivation(ctx, blank); err != nil {
		t.Fatalf("create blank: %v", err)
	}
	res, err = s.RecordActivationVerification(ctx, blank.ID, "192.0.2.15")
	if err != nil {
		t.Fatalf("blank first-IP verify: %v", err)
	}
	if res.IPChanged {
		t.Fatalf("blank first-IP reported IPChanged=true (%+v)", res)
	}
	gotBlank, err := s.FindActivationByID(ctx, blank.ID)
	if err != nil {
		t.Fatalf("reload blank: %v", err)
	}
	if gotBlank.LastVerifiedIP != "192.0.2.15" {
		t.Errorf("blank last_verified_ip = %q, want 192.0.2.15", gotBlank.LastVerifiedIP)
	}
}

func TestRecordActivationVerification_ConcurrentSameNewIP(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	ctx := context.Background()

	lic := activationLicense(t, s, ctx, 1)
	act := &model.Activation{
		LicenseID:      lic.ID,
		Identifier:     "concurrent-same",
		IdentifierType: "device",
		IPAddress:      "198.51.100.1",
		LastVerifiedIP: "198.51.100.1",
	}
	if err := s.ActivateWithinLimit(ctx, act, 1); err != nil {
		t.Fatalf("activate: %v", err)
	}

	const rounds, attempts = 10, 8
	for round := range rounds {
		newIP := "203.0.113." + string(rune('1'+round))
		if round >= 9 {
			newIP = "203.0.113.50"
		}
		start := make(chan struct{})
		results := make(chan store.ActivationVerificationResult, attempts)
		errs := make(chan error, attempts)
		var wg sync.WaitGroup
		for range attempts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				res, err := s.RecordActivationVerification(ctx, act.ID, newIP)
				if err != nil {
					errs <- err
					return
				}
				results <- res
			}()
		}
		close(start)
		wg.Wait()
		close(results)
		close(errs)

		for err := range errs {
			t.Fatalf("round %d: unexpected error: %v", round, err)
		}
		changed := 0
		for res := range results {
			if res.IPChanged {
				changed++
				if res.NewIP != newIP {
					t.Errorf("round %d: NewIP = %q, want %q", round, res.NewIP, newIP)
				}
			}
		}
		if changed != 1 {
			t.Fatalf("round %d: IPChanged count = %d, want 1", round, changed)
		}
	}
}

func TestRecordActivationVerification_ConcurrentDifferentIPs(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	ctx := context.Background()

	lic := activationLicense(t, s, ctx, 1)
	act := &model.Activation{
		LicenseID:      lic.ID,
		Identifier:     "concurrent-diff",
		IdentifierType: "device",
		IPAddress:      "198.51.100.1",
		LastVerifiedIP: "198.51.100.1",
	}
	if err := s.ActivateWithinLimit(ctx, act, 1); err != nil {
		t.Fatalf("activate: %v", err)
	}

	ips := []string{
		"203.0.113.10", "203.0.113.11", "203.0.113.12", "203.0.113.13",
		"203.0.113.14", "203.0.113.15", "203.0.113.16", "203.0.113.17",
	}
	start := make(chan struct{})
	results := make(chan store.ActivationVerificationResult, len(ips))
	errs := make(chan error, len(ips))
	var wg sync.WaitGroup
	for _, ip := range ips {
		wg.Add(1)
		go func(addr string) {
			defer wg.Done()
			<-start
			res, err := s.RecordActivationVerification(ctx, act.ID, addr)
			if err != nil {
				errs <- err
				return
			}
			results <- res
		}(ip)
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent different IPs: %v", err)
	}
	changed := 0
	for res := range results {
		if res.IPChanged {
			changed++
		}
	}
	if changed != len(ips) {
		t.Errorf("IPChanged count = %d, want %d (every distinct IP serialized)", changed, len(ips))
	}
	got, err := s.FindActivationByID(ctx, act.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got.LastVerifiedIP == "198.51.100.1" || got.LastVerifiedIP == "" {
		t.Errorf("last_verified_ip = %q, expected one of the new IPs", got.LastVerifiedIP)
	}
}

func TestRecordActivationVerification_ErrorStates(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	ctx := context.Background()

	// Missing activation ID returns sql.ErrNoRows and IPChanged=false.
	res, err := s.RecordActivationVerification(ctx, "00000000-0000-0000-0000-000000000000", "203.0.113.5")
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing activation err = %v, want sql.ErrNoRows", err)
	}
	if res.IPChanged {
		t.Fatalf("missing activation reported IPChanged=true")
	}

	// Closed DB returns an error and IPChanged=false.
	lic := activationLicense(t, s, ctx, 1)
	act := &model.Activation{
		LicenseID:      lic.ID,
		Identifier:     "closed-db",
		IdentifierType: "device",
		IPAddress:      "198.51.100.1",
		LastVerifiedIP: "198.51.100.1",
	}
	if err := s.ActivateWithinLimit(ctx, act, 1); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	res, err = s.RecordActivationVerification(ctx, act.ID, "203.0.113.9")
	if err == nil {
		t.Fatal("expected error on closed DB, got nil")
	}
	if res.IPChanged {
		t.Fatalf("closed DB reported IPChanged=true")
	}
}
