package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"

	"github.com/tabloy/keygate/internal/model"
)

type blockingAuditDriver struct {
	started  chan struct{}
	release  chan struct{}
	once     sync.Once
	finished atomic.Bool
	closed   atomic.Bool
}

func (d *blockingAuditDriver) Open(string) (driver.Conn, error) {
	return &blockingAuditConn{d: d}, nil
}

type blockingAuditConn struct {
	d *blockingAuditDriver
}

func (c *blockingAuditConn) Prepare(string) (driver.Stmt, error) { return nil, nil }
func (c *blockingAuditConn) Close() error {
	c.d.closed.Store(true)
	return nil
}
func (c *blockingAuditConn) Begin() (driver.Tx, error) { return nil, nil }

func (c *blockingAuditConn) ExecContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
	c.d.once.Do(func() { close(c.d.started) })
	<-c.d.release
	c.d.finished.Store(true)
	return driver.RowsAffected(1), nil
}

func (c *blockingAuditConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	c.d.once.Do(func() { close(c.d.started) })
	<-c.d.release
	c.d.finished.Store(true)
	return emptyRows{}, nil
}

type emptyRows struct{}

func (emptyRows) Columns() []string              { return nil }
func (emptyRows) Close() error                   { return nil }
func (emptyRows) Next([]driver.Value) error      { return io.EOF }

func TestCloseWaitsForInFlightAuditWrites(t *testing.T) {
	drv := &blockingAuditDriver{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	sqldb := sql.OpenDB(&blockingAuditConnector{drv: drv})
	s := &Store{DB: bun.NewDB(sqldb, pgdialect.New())}

	// Keep ProductID non-empty so Audit skips ProductOfAudited and goes straight to INSERT.
	s.Audit(context.Background(), &model.AuditLog{
		Entity:    "license",
		EntityID:  "lic-1",
		ProductID: "prod-1",
		Action:    "revoked",
		ActorType: "admin",
	})

	<-drv.started

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- s.Close()
	}()

	select {
	case err := <-closeDone:
		t.Fatalf("Close returned early (%v) before in-flight Audit insert finished", err)
	case <-time.After(50 * time.Millisecond):
	}

	if drv.closed.Load() {
		t.Fatal("database connection was closed while Audit insert was still in flight")
	}

	close(drv.release)

	if err := <-closeDone; err != nil {
		t.Fatalf("Close returned error: %v", err)
	}
	if !drv.finished.Load() {
		t.Fatal("Audit insert did not finish before Close returned")
	}

	// Post-close Audit calls must be a safe no-op.
	s.Audit(context.Background(), &model.AuditLog{
		Entity:    "license",
		EntityID:  "lic-2",
		ProductID: "prod-1",
		Action:    "revoked",
		ActorType: "admin",
	})
}

type blockingAuditConnector struct {
	drv *blockingAuditDriver
}

func (c *blockingAuditConnector) Connect(context.Context) (driver.Conn, error) {
	return c.drv.Open("")
}

func (c *blockingAuditConnector) Driver() driver.Driver {
	return c.drv
}
