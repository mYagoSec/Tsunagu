package graph

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/99designs/gqlgen/graphql"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
)

// seedLibraryChapterMetricsBenchmark creates a disposable SQLite database with
// active sources, duplicate numbered chapters, read progress, bookmarks and
// file-backed downloads. It never opens or modifies a user's database.
func seedLibraryChapterMetricsBenchmark(b *testing.B, mediaCount, chaptersPerMedia int) (*sql.DB, []int64) {
	b.Helper()
	conn, err := db.Open(filepath.Join(b.TempDir(), "library-metrics.db"))
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		conn.Close()
		b.Fatal(err)
	}
	defer tx.Rollback()

	mediaStmt, err := tx.PrepareContext(ctx, `INSERT INTO media (external_id, content_type, title, added_at)
		VALUES (?, 'manga', ?, '2026-01-01 00:00:00')`)
	if err != nil {
		conn.Close()
		b.Fatal(err)
	}
	sourceStmt, err := tx.PrepareContext(ctx, `INSERT INTO media_sources (media_id, kind, external_id, title, priority)
		VALUES (?, 'extension', ?, ?, 0)`)
	if err != nil {
		mediaStmt.Close()
		conn.Close()
		b.Fatal(err)
	}
	chapterStmt, err := tx.PrepareContext(ctx, `INSERT INTO chapters
		(media_id, source_id, external_id, title, number, source_order, bookmarked)
		VALUES (?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		mediaStmt.Close()
		sourceStmt.Close()
		conn.Close()
		b.Fatal(err)
	}
	progressStmt, err := tx.PrepareContext(ctx, `INSERT INTO reading_progress (media_id, chapter_id, progress, completed)
		VALUES (?, ?, 1.0, TRUE)`)
	if err != nil {
		mediaStmt.Close()
		sourceStmt.Close()
		chapterStmt.Close()
		conn.Close()
		b.Fatal(err)
	}
	downloadStmt, err := tx.PrepareContext(ctx, `INSERT INTO downloads (chapter_id, status) VALUES (?, 'done')`)
	if err != nil {
		mediaStmt.Close()
		sourceStmt.Close()
		chapterStmt.Close()
		progressStmt.Close()
		conn.Close()
		b.Fatal(err)
	}
	pageStmt, err := tx.PrepareContext(ctx, `INSERT INTO manga_pages (chapter_id, page_number, local_path)
		VALUES (?, 1, ?)`)
	if err != nil {
		mediaStmt.Close()
		sourceStmt.Close()
		chapterStmt.Close()
		progressStmt.Close()
		downloadStmt.Close()
		conn.Close()
		b.Fatal(err)
	}

	keys := make([]int64, 0, mediaCount)
	for mediaIndex := 0; mediaIndex < mediaCount; mediaIndex++ {
		externalID := fmt.Sprintf("benchmark-media-%04d", mediaIndex)
		result, err := mediaStmt.ExecContext(ctx, externalID, fmt.Sprintf("Benchmark title %04d", mediaIndex))
		if err != nil {
			b.Fatal(err)
		}
		mediaID, err := result.LastInsertId()
		if err != nil {
			b.Fatal(err)
		}
		keys = append(keys, mediaID)

		result, err = sourceStmt.ExecContext(ctx, mediaID, externalID, fmt.Sprintf("Benchmark source %04d", mediaIndex))
		if err != nil {
			b.Fatal(err)
		}
		sourceID, err := result.LastInsertId()
		if err != nil {
			b.Fatal(err)
		}

		for chapterIndex := 0; chapterIndex < chaptersPerMedia; chapterIndex++ {
			// Two rows share each positive chapter number, reproducing common
			// duplicate/scanlator data. Completed progress is intentionally sparse.
			number := float64(chapterIndex/2 + 1)
			bookmarked := chapterIndex%17 == 0
			result, err = chapterStmt.ExecContext(ctx, mediaID, sourceID,
				fmt.Sprintf("chapter-%04d", chapterIndex),
				fmt.Sprintf("Chapter %04d", chapterIndex),
				number, chapterIndex+1, bookmarked)
			if err != nil {
				b.Fatal(err)
			}
			chapterID, err := result.LastInsertId()
			if err != nil {
				b.Fatal(err)
			}
			if chapterIndex%10 == 0 {
				if _, err := progressStmt.ExecContext(ctx, mediaID, chapterID); err != nil {
					b.Fatal(err)
				}
			}
			if chapterIndex%50 == 0 {
				if _, err := downloadStmt.ExecContext(ctx, chapterID); err != nil {
					b.Fatal(err)
				}
				if _, err := pageStmt.ExecContext(ctx, chapterID, fmt.Sprintf("/benchmark/pages/%d.jpg", chapterID)); err != nil {
					b.Fatal(err)
				}
			}
		}
	}

	for _, stmt := range []*sql.Stmt{mediaStmt, sourceStmt, chapterStmt, progressStmt, downloadStmt, pageStmt} {
		if err := stmt.Close(); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		conn.Close()
		b.Fatal(err)
	}
	return conn, keys
}

func runSeparateLibraryMetricQueries(ctx context.Context, q *sqlcgen.Queries, keys []int64) error {
	if _, err := q.CountChaptersByMediaIDs(ctx, keys); err != nil {
		return err
	}
	if _, err := q.CountUnreadChaptersByMediaIDs(ctx, keys); err != nil {
		return err
	}
	if _, err := q.CountBookmarkedChaptersByMediaIDs(ctx, keys); err != nil {
		return err
	}
	_, err := q.CountDownloadedChaptersByMediaIDs(ctx, keys)
	return err
}

// BenchmarkLibraryChapterMetrics compares the current GraphQL DataLoader query
// with the four independent aggregate queries it replaced. The fixture is local
// and synthetic; the benchmark measures SQLite/backend work, not UI rendering.
func BenchmarkLibraryChapterMetrics(b *testing.B) {
	b.StopTimer()
	conn, allKeys := seedLibraryChapterMetricsBenchmark(b, 100, 300)
	defer conn.Close()

	q := sqlcgen.New(conn)
	loader := libraryChapterMetricsByMediaFn(q)
	ctx := graphql.WithOperationContext(context.Background(), &graphql.OperationContext{OperationName: "Library"})

	for _, keyCount := range []int{12, 48, 100} {
		keys := allKeys[:keyCount]
		b.Run(fmt.Sprintf("batched_loader/keys_%d", keyCount), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				metrics, errs := loader(ctx, keys)
				if len(metrics) != keyCount {
					b.Fatalf("loader returned %d metrics, want %d", len(metrics), keyCount)
				}
				for _, err := range errs {
					if err != nil {
						b.Fatal(err)
					}
				}
			}
		})
		b.Run(fmt.Sprintf("four_query_baseline/keys_%d", keyCount), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := runSeparateLibraryMetricQueries(ctx, q, keys); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}


// BenchmarkLatestChapterByMediaIDs measures the active-source latest-chapter
// lookup against the same disposable 100-title / 30,000-chapter fixture.
// The benchmark exercises the indexed SQL path, not GraphQL or UI rendering.
func BenchmarkLatestChapterByMediaIDs(b *testing.B) {
	b.StopTimer()
	conn, allKeys := seedLibraryChapterMetricsBenchmark(b, 100, 300)
	defer conn.Close()

	q := sqlcgen.New(conn)
	for _, keyCount := range []int{12, 48, 100} {
		keys := allKeys[:keyCount]
		b.Run(fmt.Sprintf("keys_%d", keyCount), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rows, err := q.LatestChapterByMediaIDs(context.Background(), keys)
				if err != nil {
					b.Fatal(err)
				}
				if len(rows) != keyCount {
					b.Fatalf("latest chapter query returned %d rows, want %d", len(rows), keyCount)
				}
			}
		})
	}
}
