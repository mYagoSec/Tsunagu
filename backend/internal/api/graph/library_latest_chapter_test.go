package graph

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
)

func TestLatestChapterByMediaIDsUsesActiveSourceAndNewestOrder(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "latest-chapter.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	ctx := context.Background()
	insertMedia := func(externalID string) int64 {
		t.Helper()
		result, err := conn.ExecContext(ctx, `INSERT INTO media (external_id, content_type, title)
			VALUES (?, 'manga', ?)`, externalID, externalID)
		if err != nil {
			t.Fatal(err)
		}
		id, err := result.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	insertSource := func(mediaID int64, externalID string, priority int64) int64 {
		t.Helper()
		result, err := conn.ExecContext(ctx, `INSERT INTO media_sources
			(media_id, kind, external_id, title, priority)
			VALUES (?, 'extension', ?, ?, ?)`, mediaID, externalID, externalID, priority)
		if err != nil {
			t.Fatal(err)
		}
		id, err := result.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	insertChapter := func(mediaID, sourceID int64, externalID string, number float64, sourceOrder int64) int64 {
		t.Helper()
		result, err := conn.ExecContext(ctx, `INSERT INTO chapters
			(media_id, source_id, external_id, title, number, source_order)
			VALUES (?, ?, ?, ?, ?, ?)`, mediaID, sourceID, externalID, externalID, number, sourceOrder)
		if err != nil {
			t.Fatal(err)
		}
		id, err := result.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	mediaID := insertMedia("latest-active-source")
	activeSourceID := insertSource(mediaID, "active", 0)
	alternateSourceID := insertSource(mediaID, "alternate", 1)
	insertChapter(mediaID, activeSourceID, "active-10", 10, 100)
	insertChapter(mediaID, activeSourceID, "active-12-first", 12, 110)
	expectedID := insertChapter(mediaID, activeSourceID, "active-12-latest-order", 12, 120)
	insertChapter(mediaID, alternateSourceID, "alternate-99", 99, 999)

	emptyMediaID := insertMedia("latest-empty-source")
	insertSource(emptyMediaID, "empty-active", 0)
	unattachedMediaID := insertMedia("latest-no-source")

	rows, err := sqlcgen.New(conn).LatestChapterByMediaIDs(ctx, []int64{
		mediaID, emptyMediaID, unattachedMediaID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("latest chapter query returned %d rows, want exactly 1", len(rows))
	}
	if rows[0].ID != expectedID {
		t.Fatalf("latest chapter id = %d, want active-source latest id %d", rows[0].ID, expectedID)
	}
	if rows[0].MediaID != mediaID || rows[0].SourceID != activeSourceID {
		t.Fatalf("latest chapter = media %d/source %d, want media %d/active source %d",
			rows[0].MediaID, rows[0].SourceID, mediaID, activeSourceID)
	}

	planRows, err := conn.QueryContext(ctx, `EXPLAIN QUERY PLAN
		SELECT id FROM chapters
		WHERE source_id = ?
		ORDER BY number DESC, source_order DESC
		LIMIT 1`, activeSourceID)
	if err != nil {
		t.Fatal(err)
	}
	defer planRows.Close()
	usesIndex := false
	for planRows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := planRows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(detail, "idx_chapters_source_number_order") {
			usesIndex = true
		}
	}
	if err := planRows.Err(); err != nil {
		t.Fatal(err)
	}
	if !usesIndex {
		t.Fatal("latest chapter lookup query plan does not use idx_chapters_source_number_order")
	}
}
