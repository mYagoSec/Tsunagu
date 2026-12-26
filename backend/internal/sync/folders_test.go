package sync

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
)

func openFolderTestSyncer(t *testing.T) (*Syncer, context.Context, *sql.DB) {
	t.Helper()
	conn, err := db.Open(filepath.Join(t.TempDir(), "folders.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return New(conn, sqlcgen.New(conn), t.TempDir(), t.TempDir()), context.Background(), conn
}

func createFolderTestRows(t *testing.T, conn *sql.DB, ctx context.Context, addedAt any) (int64, int64) {
	t.Helper()
	var mediaID int64
	if err := conn.QueryRowContext(ctx, `
		INSERT INTO media (external_id, content_type, title, added_at)
		VALUES ('local:folder-test', 'manga', 'Folder test', ?) RETURNING id
	`, addedAt).Scan(&mediaID); err != nil {
		t.Fatal(err)
	}
	var folderID int64
	if err := conn.QueryRowContext(ctx, `
		INSERT INTO folders (name, kind) VALUES ('Folder test', 'custom') RETURNING id
	`).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	return mediaID, folderID
}

func TestAddMediaToFolderDoesNotRewriteExistingLibraryMembership(t *testing.T) {
	s, ctx, conn := openFolderTestSyncer(t)
	mediaID, folderID := createFolderTestRows(t, conn, ctx, "2026-12-26 00:00:00")
	if _, err := conn.ExecContext(ctx, "CREATE TABLE library_write_audit (writes INTEGER NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "INSERT INTO library_write_audit (writes) VALUES (0)"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `
		CREATE TRIGGER audit_redundant_library_write
		AFTER UPDATE OF added_at ON media
		BEGIN
			UPDATE library_write_audit SET writes = writes + 1;
		END;
	`); err != nil {
		t.Fatal(err)
	}

	if err := s.AddMediaToFolder(ctx, nil, mediaID, folderID); err != nil {
		t.Fatalf("foldering an existing library item: %v", err)
	}
	var writes, links int
	if err := conn.QueryRowContext(ctx, "SELECT writes FROM library_write_audit").Scan(&writes); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM media_folders WHERE media_id = ? AND folder_id = ?", mediaID, folderID).Scan(&links); err != nil {
		t.Fatal(err)
	}
	if writes != 0 {
		t.Fatalf("foldering rewrote library membership %d times, want no redundant write", writes)
	}
	if links != 1 {
		t.Fatalf("folder relation count = %d, want 1", links)
	}
}

func TestAddMediaToFolderAddsNewTitleToLibrary(t *testing.T) {
	s, ctx, conn := openFolderTestSyncer(t)
	mediaID, folderID := createFolderTestRows(t, conn, ctx, nil)
	if err := s.AddMediaToFolder(ctx, nil, mediaID, folderID); err != nil {
		t.Fatalf("foldering a new local title: %v", err)
	}
	var addedAtValid bool
	if err := conn.QueryRowContext(ctx, "SELECT added_at IS NOT NULL FROM media WHERE id = ?", mediaID).Scan(&addedAtValid); err != nil {
		t.Fatal(err)
	}
	if !addedAtValid {
		t.Fatal("foldering a new title did not add it to the library")
	}
	var links int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM media_folders WHERE media_id = ? AND folder_id = ?", mediaID, folderID).Scan(&links); err != nil {
		t.Fatal(err)
	}
	if links != 1 {
		t.Fatalf("folder relation count = %d, want 1", links)
	}
}
