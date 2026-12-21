package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/db/sqlcgen"
)

func TestSourceCoverChangesInvalidateOnlyNonOverrideCache(t *testing.T) {
	conn, err := Open(filepath.Join(t.TempDir(), "covers.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	q := sqlcgen.New(conn)
	ctx := context.Background()

	insert := func(externalID, title, coverPath, localPath, override string) int64 {
		t.Helper()
		result, err := conn.ExecContext(ctx, `
INSERT INTO media (extension_name, external_id, content_type, title, cover_path, cover_local_path, cover_override)
VALUES ('Test', ?, 'manga', ?, ?, ?, ?)`,
			externalID, title, nullable(coverPath), nullable(localPath), nullable(override))
		if err != nil {
			t.Fatal(err)
		}
		id, err := result.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	assertLocalPath := func(id int64, want string) {
		t.Helper()
		var got sql.NullString
		if err := conn.QueryRowContext(ctx, "SELECT cover_local_path FROM media WHERE id = ?", id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if want == "" {
			if got.Valid && got.String != "" {
				t.Fatalf("media %d local cover = %q, want empty", id, got.String)
			}
			return
		}
		if !got.Valid || got.String != want {
			t.Fatalf("media %d local cover = %#v, want %q", id, got, want)
		}
	}

	bareID := insert("bare", "bare", "https://covers.example/old.jpg", "covers/bare-old.jpg", "")
	if _, err := q.UpdateMediaBare(ctx, sqlcgen.UpdateMediaBareParams{
		Title: "bare", CoverPath: sql.NullString{String: "https://covers.example/new.jpg", Valid: true}, ID: bareID,
	}); err != nil {
		t.Fatal(err)
	}
	assertLocalPath(bareID, "")

	detailsID := insert("details", "details", "https://covers.example/old.jpg", "covers/details-override.jpg", "https://covers.example/custom.jpg")
	if _, err := q.UpdateMediaDetails(ctx, sqlcgen.UpdateMediaDetailsParams{
		Title: "details", CoverPath: "https://covers.example/new.jpg", ID: detailsID,
	}); err != nil {
		t.Fatal(err)
	}
	assertLocalPath(detailsID, "covers/details-override.jpg")

	unchangedID := insert("unchanged", "unchanged", "https://covers.example/same.jpg", "covers/unchanged.jpg", "")
	if _, err := q.UpdateMediaBare(ctx, sqlcgen.UpdateMediaBareParams{
		Title: "unchanged", CoverPath: sql.NullString{String: "https://covers.example/same.jpg", Valid: true}, ID: unchangedID,
	}); err != nil {
		t.Fatal(err)
	}
	assertLocalPath(unchangedID, "covers/unchanged.jpg")

	sourcelessID := insert("sourceless", "sourceless", "https://covers.example/old.jpg", "covers/sourceless-old.jpg", "")
	if _, err := q.UpdateSourcelessMedia(ctx, sqlcgen.UpdateSourcelessMediaParams{
		Title: "sourceless", CoverPath: sql.NullString{String: "https://covers.example/new.jpg", Valid: true}, ID: sourcelessID,
	}); err != nil {
		t.Fatal(err)
	}
	assertLocalPath(sourcelessID, "")
}

func nullable(value string) any {
	if value == "" {
		return nil
	}
	return value
}
