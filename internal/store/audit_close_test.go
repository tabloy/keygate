package store_test

import (
	"context"
	"testing"

	"github.com/tabloy/keygate/internal/model"
)

// Audit's write runs in a background goroutine, so Close must wait for
// it: otherwise a shutdown right after a handler commits and answers
// 200 can cut the insert off mid-flight, silently losing the audit
// row for an action that already took effect.
func TestCloseWaitsForInFlightAuditWrites(t *testing.T) {
	s := setupTestDB(t)
	lic := createTestLicense(t, s, context.Background())

	s.Audit(context.Background(), &model.AuditLog{
		Entity: "license", EntityID: lic.ID, Action: "test_close_wait", ActorType: "test",
	})
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// s's pool is closed now; read back through a fresh connection.
	s2 := setupTestDB(t)
	defer s2.Close()
	var n int
	if err := s2.DB.NewRaw(
		"SELECT count(*) FROM audit_logs WHERE entity_id = ? AND action = ?", lic.ID, "test_close_wait",
	).Scan(context.Background(), &n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Errorf("audit row count = %d, want 1: Close returned before the background write finished", n)
	}
}

// A background loop bound to the server's shutdown context (the expiry
// checker, a webhook retry loop) can still call Audit after main's
// cancel() but before Close runs. Calling WaitGroup.Add once Wait has
// started is undefined behavior, not just a race to lose the write
// cleanly, so Audit must refuse to add to the WaitGroup once Close has
// begun, rather than racing it.
func TestAuditAfterCloseIsDroppedNotRaced(t *testing.T) {
	s := setupTestDB(t)
	lic := createTestLicense(t, s, context.Background())

	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Must not panic, and must not block waiting on a pool that is
	// already closed.
	s.Audit(context.Background(), &model.AuditLog{
		Entity: "license", EntityID: lic.ID, Action: "test_audit_after_close", ActorType: "test",
	})

	s2 := setupTestDB(t)
	defer s2.Close()
	var n int
	if err := s2.DB.NewRaw(
		"SELECT count(*) FROM audit_logs WHERE entity_id = ? AND action = ?", lic.ID, "test_audit_after_close",
	).Scan(context.Background(), &n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Errorf("audit row count = %d, want 0: a call after Close should be dropped, not written", n)
	}
}
