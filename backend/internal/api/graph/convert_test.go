package graph

import "testing"

func TestParseSourceLabel(t *testing.T) {
	cases := []struct{ in, kind, server string }{
		{"HD-2 - Dub - 1080p (1920x1080) - 1.14 MB/s", "dub", "HD-2"},
		{"HD-1 - Soft Sub - 720p (1280x720)", "softsub", "HD-1"},
		{"StreamHG - Hard Sub - 480p", "hardsub", "StreamHG"},
		{"Doodstream - Dub - Doodstream mirror", "dub", "Doodstream"},
		{"1080p", "", ""},
		{"Vidstreaming", "", ""},
	}
	for _, c := range cases {
		k, s := parseSourceLabel(c.in)
		if k != c.kind || s != c.server {
			t.Errorf("%q => (%q,%q), want (%q,%q)", c.in, k, s, c.kind, c.server)
		}
	}
}

package graph

import (
	"database/sql"
	"testing"
	"time"

	"tsunagu/backend/internal/db/sqlcgen"
)

func TestToMediaIncludesChaptersSyncedAt(t *testing.T) {
	want := time.Date(2026, time.December, 22, 10, 30, 0, 0, time.UTC)
	got := toMedia(sqlcgen.Medium{
		ID:               7,
		ContentType:      "manga",
		Title:            "Synced title",
		ChaptersSyncedAt: sql.NullTime{Time: want, Valid: true},
	}, "")

	if got.ChaptersSyncedAt == nil {
		t.Fatal("chaptersSyncedAt is nil")
	}
	if !got.ChaptersSyncedAt.Equal(want) {
		t.Fatalf("chaptersSyncedAt = %s, want %s", got.ChaptersSyncedAt, want)
	}
}
