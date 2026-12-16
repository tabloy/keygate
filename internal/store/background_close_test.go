package store_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/tabloy/keygate/internal/store"
)

// RunInBackground is what NotifyLimitReached (internal/service) runs
// through instead of a bare "go", precisely so Close can't cut one off
// mid-write the way the untracked goroutine used to: Close waits for
// work already running, and anything that tries to start once Close
// has begun is dropped instead of racing the wait in progress.
func TestCloseWaitsForInFlightBackgroundWork(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("skipping integration test: TEST_DATABASE_URL not set")
	}
	s, err := store.New(dsn)
	if err != nil {
		t.Skipf("skipping integration test: %v", err)
	}
	if err := s.RunMigrations("../../db/migrations"); err != nil {
		t.Fatalf("migrations failed: %v", err)
	}

	started := make(chan struct{})
	finished := make(chan struct{})
	s.RunInBackground(func(ctx context.Context) {
		close(started)
		time.Sleep(100 * time.Millisecond)
		close(finished)
	})
	<-started

	done := make(chan struct{})
	go func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		close(done)
	}()

	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight background work was cut off instead of waited for")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return after the in-flight work finished")
	}

	// A call that arrives after Close has begun must be dropped, not
	// raced against the Wait that already returned (or run forever
	// against a closed pool).
	ran := false
	s.RunInBackground(func(ctx context.Context) { ran = true })
	time.Sleep(50 * time.Millisecond)
	if ran {
		t.Fatal("RunInBackground ran work after Close instead of dropping it")
	}
}
