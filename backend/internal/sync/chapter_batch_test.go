package sync

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
)

func TestUpsertChapterSummariesBatchesRowsAndPreservesUserState(t *testing.T) {
	ctx := context.Background()
	conn, err := db.Open(filepath.Join(t.TempDir(), "chapters.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	for _, statement := range []string{
		`INSERT INTO media (id, extension_name, external_id, content_type, title, added_at)
		 VALUES (1, 'Extension', 'entry-1', 'manga', 'Series', CURRENT_TIMESTAMP)`,
		`INSERT INTO media_sources (id, media_id, package_name, external_id, priority)
		 VALUES (1, 1, 'pkg.extension', 'entry-1', 0)`,
	} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}

	q := sqlcgen.New(conn)
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	qtx := q.WithTx(tx)
	source := sqlcgen.MediaSource{ID: 1, MediaID: 1}

	// The existing external ID must keep its database identity so all foreign
	// keys (progress, bookmarks, downloads and page cache) remain attached.
	existing, err := qtx.CreateChapter(ctx, sqlcgen.CreateChapterParams{
		MediaID:     source.MediaID,
		SourceID:    source.ID,
		ExternalID:  "chapter-000",
		Title:       sql.NullString{String: "Old title", Valid: true},
		Number:      sql.NullFloat64{Float64: 99, Valid: true},
		SourceOrder: sql.NullInt64{Int64: 99, Valid: true},
		Scanlator:   "old scanlator",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chapters SET bookmarked = 1 WHERE id = ?`, existing.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO reading_progress (media_id, chapter_id, progress, completed)
		VALUES (?, ?, 0.65, FALSE)
	`, source.MediaID, existing.ID); err != nil {
		t.Fatal(err)
	}

	// More than two batches exercises bounded parameter counts and the
	// stable per-source order assigned across batch boundaries.
	const total = 205
	summaries := make([]chapterSummary, total)
	for i := range summaries {
		summaries[i] = chapterSummary{
			SourceID:  fmt.Sprintf("chapter-%03d", i),
			Name:      fmt.Sprintf("Chapter %d", i),
			Number:    float64(i + 1),
			UploadTS:  int64(1_700_000_000_000 + i*1_000),
			Scanlator: "scanlator",
		}
	}

	if err := upsertChapterSummaries(ctx, tx, source, summaries); err != nil {
		t.Fatal(err)
	}
	chapters, err := qtx.ListChaptersBySource(ctx, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(chapters) != total {
		t.Fatalf("stored %d chapters, want %d", len(chapters), total)
	}

	var updated sqlcgen.Chapter
	for _, chapter := range chapters {
		if chapter.ExternalID == "chapter-000" {
			updated = chapter
			break
		}
	}
	if updated.ID != existing.ID {
		t.Fatalf("existing chapter ID changed from %d to %d", existing.ID, updated.ID)
	}
	if updated.Title.String != "Chapter 0" || updated.Number.Float64 != 1 || updated.SourceOrder.Int64 != 0 {
		t.Fatalf("existing chapter metadata not updated: title=%q number=%v order=%v",
			updated.Title.String, updated.Number.Float64, updated.SourceOrder.Int64)
	}
	if updated.UploadedAt.Int64 != 1_700_000_000 {
		t.Fatalf("uploaded_at = %d, want %d", updated.UploadedAt.Int64, 1_700_000_000)
	}
	if !updated.Bookmarked {
		t.Fatal("existing chapter bookmark was lost")
	}

	var progress float64
	var completed bool
	if err := tx.QueryRowContext(ctx,
		`SELECT progress, completed FROM reading_progress WHERE media_id = ? AND chapter_id = ?`,
		source.MediaID, existing.ID,
	).Scan(&progress, &completed); err != nil {
		t.Fatal(err)
	}
	if progress != 0.65 || completed {
		t.Fatalf("existing reading progress changed: progress=%v completed=%v", progress, completed)
	}

	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
