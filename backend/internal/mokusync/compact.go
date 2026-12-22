package mokusync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"sync"
	"time"
)

// Ignores silent devices; if one returns, titles deleted meanwhile can reappear.
var staleAfter = 60 * 24 * time.Hour

// mergeSeen records what node just said it holds, and what it relayed about other devices.
func (e *Engine) mergeSeen(ctx context.Context, tx *sql.Tx, node string, vv VersionVector, relayed map[string]Seen) error {
	if node != "" && node != e.node {
		if err := upsertSeen(ctx, tx, node, Seen{VV: vv, At: nowMillis()}); err != nil {
			return err
		}
	}
	for n, s := range relayed {
		if n == e.node || n == node || n == "" {
			continue
		}
		if err := upsertSeen(ctx, tx, n, s); err != nil {
			return err
		}
	}
	return nil
}

func upsertSeen(ctx context.Context, tx *sql.Tx, node string, s Seen) error {
	var raw string
	var at int64
	cur := VersionVector{}
	err := tx.QueryRowContext(ctx, `SELECT vv, reported_at FROM sync_seen WHERE node = ?`, node).Scan(&raw, &at)
	switch {
	case err == nil:
		if err := json.Unmarshal([]byte(raw), &cur); err != nil {
			return err
		}
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	grew := false
	for o, n := range s.VV {
		if n > cur[o] {
			cur[o], grew = n, true
		}
	}
	// Report times only matter at the scale of staleAfter, so a quiet exchange writes nothing.
	if !grew && s.At-at < time.Minute.Milliseconds() {
		return nil
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO sync_seen (node, vv, reported_at) VALUES (?, ?, ?)
		ON CONFLICT(node) DO UPDATE SET vv = excluded.vv, reported_at = excluded.reported_at`, node, string(mustJSON(cur)), max(at, s.At))
	return err
}

// seenMatrix is what this device knows every device holds, itself included.
func (e *Engine) seenMatrix(ctx context.Context, q querier) (map[string]Seen, error) {
	mine, err := versionVector(ctx, q)
	if err != nil {
		return nil, err
	}
	out := map[string]Seen{e.node: {VV: mine, At: nowMillis()}}
	rows, err := q.QueryContext(ctx, `SELECT node, vv, reported_at FROM sync_seen`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var node, raw string
		var s Seen
		if err := rows.Scan(&node, &raw, &s.At); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &s.VV); err != nil {
			return nil, err
		}
		if node != e.node {
			out[node] = s
		}
	}
	return out, rows.Err()
}

// A compaction pass releases SQLite's writer lock between bounded batches so
// maintenance cannot stall library, chapter-sync, or download writes.
const compactBatchSize = 64

type compactCursor struct {
	origin string
	seq    int64
	valid  bool
}

func (e *Engine) Compact(ctx context.Context) (int, error) {
	totalDropped := 0
	cursor := compactCursor{}
	for {
		dropped, next, more, err := e.compactBatch(ctx, cursor)
		if err != nil {
			return totalDropped, err
		}
		totalDropped += dropped
		if !more {
			return totalDropped, nil
		}
		cursor = next
		// Give interactive writers waiting on SQLite a chance between batches.
		select {
		case <-ctx.Done():
			return totalDropped, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// compactBatch examines at most one page of removal records. The cursor advances
// over every examined row, including tombstones that are not safe to delete yet.
func (e *Engine) compactBatch(ctx context.Context, after compactCursor) (dropped int, next compactCursor, more bool, err error) {
	err = e.write(ctx, "compact", func(tx *sql.Tx) error {
		seen, err := e.seenMatrix(ctx, tx)
		if err != nil {
			return err
		}
		mine := seen[e.node].VV
		cutoff := nowMillis() - staleAfter.Milliseconds()
		stable := VersionVector{}
		for o, n := range mine {
			stable[o] = n
		}
		others := 0
		for node, s := range seen {
			if node == e.node || s.At < cutoff {
				continue
			}
			others++
			for o := range stable {
				stable[o] = min(stable[o], s.VV[o])
			}
		}

		// This filter/order pair is backed by the partial removal index from migration 0038.
		// Without it SQLite scans the full operation log to find sparse tombstones.
		query := `SELECT origin, seq, tags FROM sync_ops WHERE type = 'remove'`
		args := make([]any, 0, 3)
		if after.valid {
			query += ` AND (origin, seq) > (?, ?)`
			args = append(args, after.origin, after.seq)
		}
		query += ` ORDER BY origin, seq LIMIT ?`
		args = append(args, compactBatchSize)
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		type removal struct {
			origin string
			seq    int64
			tags   []string
		}
		gone := make([]removal, 0, compactBatchSize)
		scanned := 0
		for rows.Next() {
			var r removal
			var tags sql.NullString
			if err := rows.Scan(&r.origin, &r.seq, &tags); err != nil {
				rows.Close()
				return err
			}
			scanned++
			next = compactCursor{origin: r.origin, seq: r.seq, valid: true}

			limit, ok := stable[r.origin]
			if others == 0 {
				limit, ok = math.MaxInt64, true
			}
			if !ok || r.seq > limit {
				continue
			}
			if tags.Valid {
				if err := json.Unmarshal([]byte(tags.String), &r.tags); err != nil {
					rows.Close()
					return err
				}
			}
			gone = append(gone, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}

		for _, r := range gone {
			if _, err := tx.ExecContext(ctx, `DELETE FROM sync_ops WHERE origin = ? AND seq = ?`, r.origin, r.seq); err != nil {
				return err
			}
			for _, tag := range r.tags {
				if _, err := tx.ExecContext(ctx, `DELETE FROM sync_set_removed WHERE tag = ?`, tag); err != nil {
					return err
				}
			}
		}
		dropped = len(gone)
		more = scanned == compactBatchSize
		return nil
	})
	if err != nil {
		return 0, compactCursor{}, false, err
	}
	return dropped, next, more, nil
}

// inboundGrace covers the gap between one held exchange ending and the watcher's next one starting.
const inboundGrace = 10 * time.Second

// inbound tracks which peers are watching this instance with held exchanges.
type inbound struct {
	mu sync.Mutex
	m  map[string]*watchMark
}

type watchMark struct {
	holding int
	last    time.Time
}

func (in *inbound) mark(node string, delta int) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.m == nil {
		in.m = map[string]*watchMark{}
	}
	w := in.m[node]
	if w == nil {
		w = &watchMark{}
		in.m[node] = w
	}
	w.holding += delta
	w.last = time.Now()
}

func (in *inbound) begin(node string) { in.mark(node, 1) }
func (in *inbound) end(node string)   { in.mark(node, -1) }

func (in *inbound) watching(node string) bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	w := in.m[node]
	return w != nil && (w.holding > 0 || time.Since(w.last) < inboundGrace)
}
