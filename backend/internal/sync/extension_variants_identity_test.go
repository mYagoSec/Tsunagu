package sync

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
)

func TestExtensionSourceVariantAvailabilityIsScopedToLocalExtensionRow(t *testing.T) {
	root := t.TempDir()
	conn, err := db.Open(filepath.Join(root, "variants.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ctx := context.Background()
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO repositories (id, index_url, name)
		VALUES (1, 'https://repo-a.invalid/index.json', 'Repo A'),
		       (2, 'https://repo-b.invalid/index.json', 'Repo B')
	`); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		id  int64
		pkg string
	}{
		{1, "eu.example.reader.a"},
		{2, "eu.example.reader.b"},
	} {
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO extensions (id, repository_id, package_name, name, version, content_type, lang, apk_url)
			VALUES (?, ?, ?, ?, '1.0', 'manga', 'en', 'https://example.invalid/reader.apk')
		`, row.id, row.id, row.pkg, row.pkg); err != nil {
			t.Fatal(err)
		}
	}

	q := sqlcgen.New(conn)
	for _, row := range []struct {
		id  int64
		pkg string
	}{
		{1, "eu.example.reader.a"},
		{2, "eu.example.reader.b"},
	} {
		err := q.UpsertExtensionSourceVariant(ctx, sqlcgen.ExtensionSourceVariant{
			PackageName: row.pkg,
			SourceID:    123,
			ExtensionID: sql.NullInt64{Int64: row.id, Valid: true},
			Name:        row.pkg,
			Lang:        "en",
			ContentType: "manga",
			IsPreferred: true,
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	if err := q.MarkExtensionSourceVariantsUnavailableByExtensionID(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := q.GetExtensionSourceVariantByExtensionID(ctx, 1, 123); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("row 1 variant lookup = %v, want sql.ErrNoRows after its own refresh was invalidated", err)
	}
	remaining, err := q.GetExtensionSourceVariantByExtensionID(ctx, 2, 123)
	if err != nil {
		t.Fatalf("row 2 variant lookup: %v", err)
	}
	if !remaining.ExtensionID.Valid || remaining.ExtensionID.Int64 != 2 {
		t.Fatalf("row 2 variant was affected by row 1 refresh: %+v", remaining)
	}

	var rowOneNull, rowTwo int
	if err := conn.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM extension_source_variants WHERE extension_id IS NULL AND package_name = 'eu.example.reader.a'",
	).Scan(&rowOneNull); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM extension_source_variants WHERE extension_id = 2 AND package_name = 'eu.example.reader.b'",
	).Scan(&rowTwo); err != nil {
		t.Fatal(err)
	}
	if rowOneNull != 1 || rowTwo != 1 {
		t.Fatalf("variant ownership after invalidation: row1-null=%d row2=%d, want 1/1", rowOneNull, rowTwo)
	}
}
