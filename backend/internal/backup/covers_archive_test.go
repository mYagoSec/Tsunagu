package backup_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/backup"
	"tsunagu/backend/internal/backup/mihonpb"
	tdb "tsunagu/backend/internal/db"
)

func TestApplyMokuArchiveCoversToUnavailableSource(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "covers.db")
	conn, err := tdb.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	input := &mihonpb.Backup{
		Sources: []*mihonpb.BackupSource{{Name: "Gone Source", SourceId: 999}},
		Manga: []*mihonpb.BackupManga{{
			Source: 999, Url: "/legacy/example", Title: "Unavailable Example",
		}},
	}
	if _, err := backup.ImportDB(ctx, conn, input); err != nil {
		t.Fatalf("import unavailable title: %v", err)
	}

	png := append([]byte{137, 80, 78, 71, 13, 10, 26, 10}, []byte("test-cover-data")...)
	sum := sha256.Sum256(png)
	coverDir := filepath.Join(t.TempDir(), "covers")
	archive := &backup.MokuArchive{Covers: []backup.MokuArchiveCover{{
		SourceID: 999,
		URL:      "/legacy/example",
		Title:    "Unavailable Example",
		File:     "covers/cover.png",
		SHA256:   hex.EncodeToString(sum[:]),
		Ext:      ".png",
		Bytes:    png,
	}}}

	got, err := backup.ApplyMokuArchiveCovers(ctx, conn, coverDir, archive)
	if err != nil {
		t.Fatal(err)
	}
	if got.Imported != 1 || got.Skipped != 0 || got.Unmatched != 0 || got.Ambiguous != 0 {
		t.Fatalf("unexpected cover result: %+v", got)
	}

	var mediaID int64
	var localPath sql.NullString
	if err := conn.QueryRowContext(ctx, `
SELECT m.id, m.cover_local_path
FROM media m
JOIN media_sources s ON s.media_id = m.id
WHERE s.legacy_source_id = 999 AND s.external_id = '/legacy/example'`).Scan(&mediaID, &localPath); err != nil {
		t.Fatal(err)
	}
	if !localPath.Valid {
		t.Fatal("imported title has no local cover path")
	}
	gotBytes, err := os.ReadFile(localPath.String)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBytes) != string(png) {
		t.Fatal("restored cover bytes differ from the archive")
	}

	// A second pass is idempotent and does not replace a readable local cover.
	again, err := backup.ApplyMokuArchiveCovers(ctx, conn, coverDir, archive)
	if err != nil {
		t.Fatal(err)
	}
	if again.Imported != 0 || again.Skipped != 1 {
		t.Fatalf("second cover import = %+v; want one skipped", again)
	}
	if err := conn.QueryRowContext(ctx, "SELECT cover_local_path FROM media WHERE id = ?", mediaID).Scan(&localPath); err != nil {
		t.Fatal(err)
	}
	if localPath.String == "" {
		t.Fatal("second cover import cleared the local cover")
	}
}
