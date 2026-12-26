package mokusync

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

func TestCaptureProcessesDirtyRowsInBoundedBatches(t *testing.T) {
	n := newNode(t, "capture-batches", nil)
	const total = captureBatchSize*2 + 17

	tx, err := n.db.BeginTx(n.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(n.ctx, `INSERT INTO sync_dirty (kind, key, field, op, recorded_at)
		VALUES ('chapter', ?, 'position', 'skip', ?)`)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	for i := 0; i < total; i++ {
		if _, err := stmt.ExecContext(n.ctx, fmt.Sprintf("unused-%d", i), i+1); err != nil {
			stmt.Close()
			tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	var firstOps, firstRows int
	err = n.e.write(n.ctx, "capture_test_batch", func(tx *sql.Tx) error {
		var err error
		firstOps, firstRows, err = n.e.captureBatch(n.ctx, tx, captureBatchSize)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if firstOps != 0 || firstRows != captureBatchSize {
		t.Fatalf("first batch = (%d ops, %d rows), want (0, %d)", firstOps, firstRows, captureBatchSize)
	}
	var remaining int
	if err := n.db.QueryRowContext(n.ctx, `SELECT COUNT(*) FROM sync_dirty`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if want := total - captureBatchSize; remaining != want {
		t.Fatalf("dirty rows after first batch = %d, want %d", remaining, want)
	}

	if _, err := n.e.Capture(n.ctx); err != nil {
		t.Fatal(err)
	}
	if err := n.db.QueryRowContext(n.ctx, `SELECT COUNT(*) FROM sync_dirty`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("Capture left %d dirty rows after draining the queue", remaining)
	}
}

func TestCompactUsesPartialRemovalIndexWithManySetOperations(t *testing.T) {
	n := newNode(t, "compact-index", nil)
	const (
		liveOps = 10000
		removes = 70
	)
	tx, err := n.db.BeginTx(n.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(n.ctx, `INSERT INTO sync_ops
		(origin, seq, clock, kind, key, field, type, value, tags)
		VALUES ('compact-fixture', ?, ?, 'library', ?, 'membership', ?, ?, ?)`)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	for i := 1; i <= liveOps; i++ {
		if _, err := stmt.ExecContext(n.ctx, i, fmt.Sprintf("clock-%d", i),
			fmt.Sprintf("live-%d", i), "set", "true", nil); err != nil {
			stmt.Close()
			tx.Rollback()
			t.Fatal(err)
		}
	}
	for i := 1; i <= removes; i++ {
		tag := fmt.Sprintf("compact-tag-%03d", i)
		if _, err := tx.ExecContext(n.ctx, `INSERT INTO sync_set_removed (tag) VALUES (?)`, tag); err != nil {
			stmt.Close()
			tx.Rollback()
			t.Fatal(err)
		}
		if _, err := stmt.ExecContext(n.ctx, liveOps+i, fmt.Sprintf("clock-%d", liveOps+i),
			fmt.Sprintf("removed-%d", i), "remove", nil, fmt.Sprintf("[\"%s\"]", tag)); err != nil {
			stmt.Close()
			tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	plans := []struct {
		name  string
		query string
		args  []any
	}{
		{
			name:  "first batch",
			query: `EXPLAIN QUERY PLAN SELECT origin, seq, tags FROM sync_ops WHERE type = 'remove' ORDER BY origin, seq LIMIT ?`,
			args:  []any{compactBatchSize},
		},
		{
			name:  "cursor batch",
			query: `EXPLAIN QUERY PLAN SELECT origin, seq, tags FROM sync_ops WHERE type = 'remove' AND (origin, seq) > (?, ?) ORDER BY origin, seq LIMIT ?`,
			args:  []any{"compact-fixture", liveOps, compactBatchSize},
		},
	}
	for _, tc := range plans {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := n.db.QueryContext(n.ctx, tc.query, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for rows.Next() {
				var id, parent, notUsed int
				var detail string
				if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				found = found || strings.Contains(detail, "idx_sync_ops_remove_origin_seq")
			}
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}
			if !found {
				t.Fatalf("query planner did not choose the partial removal index")
			}
		})
	}

	dropped, err := n.e.Compact(n.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if dropped != removes {
		t.Fatalf("Compact removed %d tombstones, want %d", dropped, removes)
	}
	var remainingSet, remainingRemove, remainingTags int
	for query, dest := range map[string]*int{
		`SELECT COUNT(*) FROM sync_ops WHERE type = 'set'`:    &remainingSet,
		`SELECT COUNT(*) FROM sync_ops WHERE type = 'remove'`: &remainingRemove,
		`SELECT COUNT(*) FROM sync_set_removed`:               &remainingTags,
	} {
		if err := n.db.QueryRowContext(n.ctx, query).Scan(dest); err != nil {
			t.Fatal(err)
		}
	}
	if remainingSet != liveOps || remainingRemove != 0 || remainingTags != 0 {
		t.Fatalf("after compaction: set ops=%d, remove ops=%d, tags=%d; want %d, 0, 0",
			remainingSet, remainingRemove, remainingTags, liveOps)
	}
}
