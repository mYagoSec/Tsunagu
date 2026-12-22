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
    activeSourceID := insertSource(mediaID, "active", 0)
    alternateSourceID := insertSource(mediaID, "alternate", 1)

    insertChapter(mediaID, activeSourceID, "active-1a", 1.0, false)
    readDuplicateID := insertChapter(mediaID, activeSourceID, "active-1b", 1.0, true)
    insertChapter(mediaID, activeSourceID, "active-2", 2.0, false)
    insertChapter(mediaID, activeSourceID, "active-unnumbered-null", nil, false)
    insertChapter(mediaID, activeSourceID, "active-unnumbered-zero", 0.0, false)

    alternateReadID := insertChapter(mediaID, alternateSourceID, "alternate-3", 3.0, true)
    if _, err := conn.ExecContext(ctx, `INSERT INTO reading_progress (media_id, chapter_id, progress, completed)
        VALUES (?, ?, 1.0, TRUE)`, mediaID, readDuplicateID); err != nil {
        t.Fatal(err)
    }
    // Reading or bookmarking the inactive source must not affect the active-source metrics.
    if _, err := conn.ExecContext(ctx, `INSERT INTO reading_progress (media_id, chapter_id, progress, completed)
        VALUES (?, ?, 1.0, TRUE)`, mediaID, alternateReadID); err != nil {
        t.Fatal(err)
    }
    _ = emptyMediaID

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
        mediaID: {ChapterCount: 5, UnreadCount: 3, BookmarkedCount: 1},
        emptyMediaID: {},
    }
    for i, key := range keys {
        want := expected[key]
        if metrics[i] != want {
            t.Errorf("metrics for media %d = %+v, want %+v", key, metrics[i], want)
        }
    }

    compare := func(name string, counts []int32, rows map[int64]int32) {
        t.Helper()
        for i, key := range keys {
            if counts[i] != rows[key] {
                t.Errorf("%s for media %d = %d, want %d", name, key, counts[i], rows[key])
            }
        }
    }
    chapterByID := make(map[int64]int32, len(chapterCounts))
    for _, row := range chapterCounts { chapterByID[row.MediaID] = int32(row.ChapterCount) }
    unreadByID := make(map[int64]int32, len(unreadCounts))
    for _, row := range unreadCounts { unreadByID[row.MediaID] = int32(row.UnreadCount) }
    bookmarksByID := make(map[int64]int32, len(bookmarkCounts))
    for _, row := range bookmarkCounts { bookmarksByID[row.MediaID] = int32(row.BookmarkCount) }

    combinedChapter := make([]int32, len(keys))
    combinedUnread := make([]int32, len(keys))
    combinedBookmarks := make([]int32, len(keys))
    for i, row := range metrics {
        combinedChapter[i] = row.ChapterCount
        combinedUnread[i] = row.UnreadCount
        combinedBookmarks[i] = row.BookmarkedCount
    }
    compare("chapter count", combinedChapter, chapterByID)
    compare("unread count", combinedUnread, unreadByID)
    compare("bookmark count", combinedBookmarks, bookmarksByID)
}
