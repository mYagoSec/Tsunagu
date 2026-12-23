package sync

import (
	"context"\n\t"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
)

func TestUniqueExtensionIDForPackageName(t *testing.T) {
	t.Run("no match", func(t *testing.T) {
		if _, err := uniqueExtensionIDForPackageName("org.example.reader", nil); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("no-match error = %v, want sql.ErrNoRows", err)
		}
	})
	t.Run("exactly one match", func(t *testing.T) {
		id, err := uniqueExtensionIDForPackageName("org.example.reader", []int64{42})
		if err != nil || id != 42 {
			t.Fatalf("unique match = (%d, %v), want (42, nil)", id, err)
		}
	})
	t.Run("duplicate across repositories", func(t *testing.T) {
		if _, err := uniqueExtensionIDForPackageName("org.example.reader", []int64{42, 91}); !errors.Is(err, ErrAmbiguousExtensionPackageName) {
			t.Fatalf("ambiguous error = %v, want ErrAmbiguousExtensionPackageName", err)
		}
	})
	t.Run("invalid local ID", func(t *testing.T) {
		if _, err := uniqueExtensionIDForPackageName("org.example.reader", []int64{0}); err == nil {
			t.Fatal("invalid local extension ID was accepted")
		}
	})
}


func TestSyncerGetExtensionByPackageNameReturnsOneRepositoryOwner(t *testing.T) {
	root := t.TempDir()
	conn, err := db.Open(filepath.Join(root, "extensions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	if _, err := conn.Exec(`INSERT INTO repositories (id, index_url, name)
		VALUES (7, 'https://repo.example/index.min.json', 'Example')`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO extensions
		(id, repository_id, package_name, name, version, content_type, lang, apk_url)
		VALUES (42, 7, 'org.example.reader', 'Reader', '1.0', 'manga', 'en', 'https://repo.example/reader.apk')`); err != nil {
		t.Fatal(err)
	}

	syncer := New(conn, sqlcgen.New(conn), filepath.Join(root, "cache"), filepath.Join(root, "media"))
	got, err := syncer.GetExtensionByPackageName(context.Background(), "org.example.reader")
	if err != nil {
		t.Fatalf("GetExtensionByPackageName: %v", err)
	}
	if got.ID != 42 || got.RepositoryID != 7 {
		t.Fatalf("resolved extension row = id %d / repository %d, want 42 / 7", got.ID, got.RepositoryID)
	}

	if _, err := syncer.GetExtensionByPackageName(context.Background(), "org.example.missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing extension error = %v, want sql.ErrNoRows", err)
	}
}
