package graph

import (
	"context"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
)

func TestLibraryChapterMetricsMatchExistingQueries(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "metrics.db"))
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
		result, err := conn.ExecContext(ctx, `INSERT INTO media_sources (media_id, kind, external_id, title, priority)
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
	insertChapter := func(mediaID, sourceID int64, externalID string, number interface{}, bookmarked bool) int64 {
		t.Helper()
		result, err := conn.ExecContext(ctx, `INSERT INTO chapters
			(media_id, source_id, external_id, title, number, source_order, bookmarked)
			VALUES (?, ?, ?, ?, ?, 1, ?)`, mediaID, sourceID, externalID, externalID, number, bookmarked)
		if err != nil {
			t.Fatal(err)
		}
		id, err := result.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	mediaID := insertMedia("metrics-title")
	emptyMediaID := insertMedia("empty-title")
	var activeSourceID int64
	if err := conn.QueryRowContext(ctx, `INSERT INTO media_sources
		(media_id, kind, external_id, title, priority)
		VALUES (?, 'extension', 'active', 'active', 0)
		RETURNING id`, mediaID).Scan(&activeSourceID); err != nil {
		t.Fatalf("insert active source for media %d: %v", mediaID, err)
	}
	alternateSourceID := insertSource(mediaID, "alternate", 1)
	var activeSourceRows int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM active_sources WHERE media_id = ? AND source_id = ?`, mediaID, activeSourceID).Scan(&activeSourceRows); err != nil {
		t.Fatal(err)
	}
	if activeSourceRows != 1 {
		t.Fatalf("active source view contains %d matching rows for media %d/source %d, want 1", activeSourceRows, mediaID, activeSourceID)
	}

	insertChapter(mediaID, activeSourceID, "active-1a", 1.0, false)
	readDuplicateID := insertChapter(mediaID, activeSourceID, "active-1b", 1.0, true)
	insertChapter(mediaID, activeSourceID, "active-2", 2.0, false)
	insertChapter(mediaID, activeSourceID, "active-unnumbered-null", nil, false)
	insertChapter(mediaID, activeSourceID, "active-unnumbered-zero", 0.0, false)

	alternateReadID := insertChapter(mediaID, alternateSourceID, "alternate-3", 3.0, true)
	for _, chapterID := range []int64{readDuplicateID, alternateReadID} {
		if _, err := conn.ExecContext(ctx, `INSERT INTO reading_progress (media_id, chapter_id, progress, completed)
			VALUES (?, ?, 1.0, TRUE)`, mediaID, chapterID); err != nil {
			t.Fatal(err)
		}
	}

	var directChapterRows, directSourceRows, directActiveRows int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM chapters WHERE media_id = ?`, mediaID).Scan(&directChapterRows); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM chapters WHERE media_id = ? AND source_id = ?`, mediaID, activeSourceID).Scan(&directSourceRows); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM chapters c
		WHERE c.media_id = ? AND c.source_id IN (SELECT source_id FROM active_sources)`, mediaID).Scan(&directActiveRows); err != nil {
		t.Fatal(err)
	}
	if directChapterRows != 6 || directSourceRows != 5 || directActiveRows != 5 {
		t.Fatalf("fixture chapter rows: media=%d source=%d active-source=%d (mediaID=%d activeSourceID=%d), want 6/5/5",
			directChapterRows, directSourceRows, directActiveRows, mediaID, activeSourceID)
	}

	q := sqlcgen.New(conn)
	keys := []int64{mediaID, emptyMediaID, mediaID + 999999}
	metrics, errs := libraryChapterMetricsByMediaFn(q)(ctx, keys)
	for i, err := range errs {
		if err != nil {
			t.Fatalf("metrics[%d] error: %v", i, err)
		}
	}

	chapterCounts, err := q.CountChaptersByMediaIDs(ctx, keys)
	if err != nil {
		t.Fatal(err)
	}
	unreadCounts, err := q.CountUnreadChaptersByMediaIDs(ctx, keys)
	if err != nil {
		t.Fatal(err)
	}
	bookmarkCounts, err := q.CountBookmarkedChaptersByMediaIDs(ctx, keys)
	if err != nil {
		t.Fatal(err)
	}

	expected := map[int64]LibraryChapterMetrics{
		mediaID:      {ChapterCount: 5, UnreadCount: 3, BookmarkedCount: 1},
		emptyMediaID: {},
	}
	for i, key := range keys {
		if metrics[i] != expected[key] {
			t.Errorf("metrics for media %d = %+v, want %+v", key, metrics[i], expected[key])
		}
	}

	chapterByID := make(map[int64]int32, len(chapterCounts))
	for _, row := range chapterCounts {
		chapterByID[row.MediaID] = int32(row.ChapterCount)
	}
	unreadByID := make(map[int64]int32, len(unreadCounts))
	for _, row := range unreadCounts {
		unreadByID[row.MediaID] = int32(row.UnreadCount)
	}
	bookmarksByID := make(map[int64]int32, len(bookmarkCounts))
	for _, row := range bookmarkCounts {
		bookmarksByID[row.MediaID] = int32(row.BookmarkCount)
	}

	for i, key := range keys {
		if metrics[i].ChapterCount != chapterByID[key] {
			t.Errorf("chapter count for media %d = %d, want %d", key, metrics[i].ChapterCount, chapterByID[key])
		}
		if metrics[i].UnreadCount != unreadByID[key] {
			t.Errorf("unread count for media %d = %d, want %d", key, metrics[i].UnreadCount, unreadByID[key])
		}
		if metrics[i].BookmarkedCount != bookmarksByID[key] {
			t.Errorf("bookmark count for media %d = %d, want %d", key, metrics[i].BookmarkedCount, bookmarksByID[key])
		}
	}
}
