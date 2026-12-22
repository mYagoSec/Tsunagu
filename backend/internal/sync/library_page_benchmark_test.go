package sync

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
)

func seedLibraryPageBenchmark(b *testing.B, mediaCount int) (*Syncer, *dbHandle) {
	b.Helper()
	conn, err := db.Open(filepath.Join(b.TempDir(), "library-page.db"))
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		conn.Close()
		b.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO media (external_id, content_type, title, added_at)
		VALUES (?, 'manga', ?, ?)`)
	if err != nil {
		tx.Rollback()
		conn.Close()
		b.Fatal(err)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < mediaCount; i++ {
		externalID := fmt.Sprintf("library-benchmark-%06d", i)
		title := fmt.Sprintf("Library benchmark title %06d", i)
		addedAt := base.Add(time.Duration(i) * time.Second).Format(time.RFC3339)
		if _, err := stmt.ExecContext(ctx, externalID, title, addedAt); err != nil {
			stmt.Close()
			tx.Rollback()
			conn.Close()
			b.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		tx.Rollback()
		conn.Close()
		b.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		conn.Close()
		b.Fatal(err)
	}
	q := sqlcgen.New(conn)
	return New(conn, q, b.TempDir(), b.TempDir()), &dbHandle{close: conn.Close}
}

type dbHandle struct {
	close func() error
}

// BenchmarkQueryLibraryPage exercises the same count -> ordered ID page ->
// hydration path used by Query.library. It uses a disposable SQLite fixture.
func BenchmarkQueryLibraryPage(b *testing.B) {
	b.StopTimer()
	syncer, handle := seedLibraryPageBenchmark(b, 5000)
	defer handle.close()

	ctx := context.Background()
	inLibrary := true
	for _, tc := range []struct {
		name   string
		offset int
	}{
		{name: "first_page_48", offset: 0},
		{name: "deep_page_48", offset: 4952},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rows, total, err := syncer.QueryLibrary(ctx, LibraryQuery{
					InLibrary: &inLibrary,
					SortBy:    "added_at",
					Limit:     48,
					Offset:    tc.offset,
				})
				if err != nil {
					b.Fatal(err)
				}
				if total != 5000 || len(rows) != 48 {
					b.Fatalf("QueryLibrary returned %d of %d titles, want 48 of 5000", len(rows), total)
				}
			}
		})
	}
}
