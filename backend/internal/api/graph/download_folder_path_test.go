package graph

import (
	"context"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/dbtest"
	"tsunagu/backend/internal/db/sqlcgen"
)

func TestDownloadFolderPathByMediaIDsUsesOnePrioritizedPathPerMedia(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "library-paths.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx := context.Background()

	for _, item := range []struct {
		id          int64
		externalID  string
		contentType string
	}{
		{id: 1, externalID: "local:manga", contentType: "manga"},
		{id: 2, externalID: "local:novel", contentType: "novel"},
		{id: 3, externalID: "local:anime", contentType: "anime"},
		{id: 4, externalID: "local:empty", contentType: "manga"},
	} {
		if _, err := conn.ExecContext(ctx, `INSERT INTO media (id, extension_name, external_id, content_type, title)
			VALUES (?, 'Local', ?, ?, ?)`, item.id, item.externalID, item.contentType, item.externalID); err != nil {
			t.Fatal(err)
		}
	}
	if err := dbtest.AttachMissingSources(ctx, conn); err != nil {
		t.Fatal(err)
	}

	chapters := []struct {
		id      int64
		mediaID int64
	}{
		{id: 101, mediaID: 1},
		{id: 102, mediaID: 1},
		{id: 201, mediaID: 2},
		{id: 301, mediaID: 3},
	}
	for _, chapter := range chapters {
		if _, err := conn.ExecContext(ctx, `INSERT INTO chapters (id, media_id, source_id, external_id)
			VALUES (?, ?, ?, ?)`, chapter.id, chapter.mediaID, chapter.mediaID, "chapter-"+string(rune('0'+chapter.id%10))); err != nil {
			t.Fatal(err)
		}
	}

	// Manga chooses the lowest chapter ID, then the lowest page number.
	for _, page := range []struct {
		chapterID int64
		page      int64
		path      string
	}{
		{chapterID: 102, page: 1, path: "/library/manga/later/001.jpg"},
		{chapterID: 101, page: 2, path: "/library/manga/first/002.jpg"},
		{chapterID: 101, page: 1, path: "/library/manga/first/001.jpg"},
	} {
		if _, err := conn.ExecContext(ctx, `INSERT INTO manga_pages (chapter_id, page_number, local_path)
			VALUES (?, ?, ?)`, page.chapterID, page.page, page.path); err != nil {
			t.Fatal(err)
		}
	}
	// Lower-priority formats must never override a Manga path, and Anime must not
	// override a Novel path when both records exist for the same media.
	for _, item := range []struct {
		chapterID int64
		path      string
	}{
		{chapterID: 101, path: "/library/manga-fallback.txt"},
		{chapterID: 201, path: "/library/novel/chapter.epub"},
	} {
		if _, err := conn.ExecContext(ctx, `INSERT INTO novel_chapter_content (chapter_id, local_path)
			VALUES (?, ?)`, item.chapterID, item.path); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range []struct {
		chapterID int64
		path      string
	}{
		{chapterID: 101, path: "/library/anime-fallback.mp4"},
		{chapterID: 201, path: "/library/novel-fallback.mp4"},
		{chapterID: 301, path: "/library/anime/episode.mp4"},
	} {
		if _, err := conn.ExecContext(ctx, `INSERT INTO anime_episode_streams (chapter_id, local_path)
			VALUES (?, ?)`, item.chapterID, item.path); err != nil {
			t.Fatal(err)
		}
	}

	paths, errs := downloadFolderPathByMediaFn(sqlcgen.New(conn))(ctx, []int64{1, 2, 3, 4, 999})
	if errs != nil {
		for i, err := range errs {
			if err != nil {
				t.Fatalf("media index %d returned error: %v", i, err)
			}
		}
	}
	want := []string{
		"/library/manga",
		"/library/novel",
		"/library/anime",
		"",
		"",
	}
	for i, expected := range want {
		got := ""
		if paths[i] != nil {
			got = *paths[i]
		}
		if got != expected {
			t.Errorf("media index %d folder = %q, want %q", i, got, expected)
		}
	}
}
