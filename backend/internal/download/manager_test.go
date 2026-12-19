package download

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
)

type queryCountingDB struct {
	sqlcgen.DBTX
	mu      sync.Mutex
	queries int
	changed chan struct{}
}

func (d *queryCountingDB) QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row {
	d.mu.Lock()
	d.queries++
	d.mu.Unlock()

	select {
	case d.changed <- struct{}{}:
	default:
	}
	return d.DBTX.QueryRowContext(ctx, query, args...)
}

func (d *queryCountingDB) queryCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.queries
}

func (d *queryCountingDB) waitForQueries(target int, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for d.queryCount() < target {
		select {
		case <-d.changed:
		case <-timer.C:
			return false
		}
	}
	return true
}

func TestIdleWorkersWaitForWake(t *testing.T) {
	dir := t.TempDir()
	conn, err := db.Open(filepath.Join(dir, "tsunagu.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Errorf("close test database: %v", err)
		}
	})

	countingDB := &queryCountingDB{
		DBTX:    conn,
		changed: make(chan struct{}, 1),
	}
	manager := New(sqlcgen.New(countingDB), nil, dir, dir, "loose")
	manager.Start()
	t.Cleanup(manager.Shutdown)

	// Both workers perform their initial queue check, then remain parked.
	if !countingDB.waitForQueries(2, time.Second) {
		t.Fatalf("workers did not perform their initial queue checks; got %d", countingDB.queryCount())
	}
	time.Sleep(150 * time.Millisecond)
	if got := countingDB.queryCount(); got != 2 {
		t.Fatalf("idle workers queried the queue again without a wake: got %d queries, want 2", got)
	}

	// A queue producer's wake signal should resume one idle worker immediately.
	manager.Wake()
	if !countingDB.waitForQueries(3, time.Second) {
		t.Fatalf("worker did not check the queue after Wake; got %d queries", countingDB.queryCount())
	}
	time.Sleep(150 * time.Millisecond)
	if got := countingDB.queryCount(); got != 3 {
		t.Fatalf("worker continued polling after the queue was empty: got %d queries, want 3", got)
	}
}
