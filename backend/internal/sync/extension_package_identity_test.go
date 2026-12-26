package sync

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/repository"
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

	repoURL := "https://repo.example/index.min.json"
	repoKey, err := repository.RepositoryIdentityKey(repoURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO repositories (id, index_url, name, repository_key)
		VALUES (7, ?, 'Example', ?)`, repoURL, repoKey); err != nil {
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


func TestSyncerGetExtensionByPackageNameRejectsDuplicateRows(t *testing.T) {
	root := t.TempDir()
	conn, err := db.OpenRaw(filepath.Join(root, "duplicate-extensions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// Model the post-migration table shape without the old global UNIQUE(package_name).
	if _, err := conn.Exec(`CREATE TABLE extensions (
		id INTEGER PRIMARY KEY,
		repository_id INTEGER NOT NULL,
		package_name TEXT NOT NULL,
		name TEXT NOT NULL,
		version TEXT NOT NULL,
		content_type TEXT NOT NULL,
		lang TEXT NOT NULL,
		icon_url TEXT,
		icon_local_path TEXT,
		apk_url TEXT NOT NULL,
		jar_url TEXT,
		jar_path TEXT,
		installed BOOLEAN NOT NULL DEFAULT FALSE,
		enabled BOOLEAN NOT NULL DEFAULT TRUE,
		discovered_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		installed_at TIMESTAMP,
		installed_version TEXT,
		needs_update BOOLEAN,
		is_nsfw BOOLEAN NOT NULL DEFAULT FALSE,
		supports_latest BOOLEAN NOT NULL DEFAULT TRUE,
		source_id INTEGER NOT NULL DEFAULT 0,
		base_url TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO extensions
		(id, repository_id, package_name, name, version, content_type, lang, apk_url)
	VALUES
		(42, 1, 'org.example.unique', 'Unique', '1.0', 'manga', 'en', 'https://one.example/a.apk'),
		(51, 2, 'org.example.shared', 'Shared A', '1.0', 'manga', 'en', 'https://two.example/a.apk'),
		(91, 3, 'org.example.shared', 'Shared B', '1.0', 'manga', 'en', 'https://three.example/b.apk')`); err != nil {
		t.Fatal(err)
	}

	syncer := New(conn, sqlcgen.New(conn), filepath.Join(root, "cache"), filepath.Join(root, "media"))
	got, err := syncer.GetExtensionByPackageName(context.Background(), "org.example.unique")
	if err != nil || got.ID != 42 || got.RepositoryID != 1 {
		t.Fatalf("unique legacy lookup = (%+v, %v), want extension 42 from repository 1", got, err)
	}
	if _, err := syncer.GetExtensionByPackageName(context.Background(), "org.example.shared"); !errors.Is(err, ErrAmbiguousExtensionPackageName) {
		t.Fatalf("duplicate legacy lookup error = %v, want ErrAmbiguousExtensionPackageName", err)
	}
}


func TestSyncerGetExtensionByPackageNameDoesNotWaitForWriterLock(t *testing.T) {
	root := t.TempDir()
	conn, err := db.Open(filepath.Join(root, "extension-read-lock.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	repoURL := "https://repo.example/index.min.json"
	repoKey, err := repository.RepositoryIdentityKey(repoURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO repositories (id, index_url, name, repository_key)
		VALUES (7, ?, 'Example', ?)`, repoURL, repoKey); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO extensions
		(id, repository_id, package_name, name, version, content_type, lang, apk_url)
		VALUES (42, 7, 'org.example.reader', 'Reader', '1.0', 'manga', 'en', 'https://repo.example/reader.apk')`); err != nil {
		t.Fatal(err)
	}

	syncer := New(conn, sqlcgen.New(conn), filepath.Join(root, "cache"), filepath.Join(root, "media"))
	writer, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.ExecContext(context.Background(), `UPDATE extensions SET name = 'Writer Pending' WHERE id = 42`); err != nil {
		_ = writer.Rollback()
		t.Fatal(err)
	}

	lookupDone := make(chan error, 1)
	go func() {
		got, lookupErr := syncer.GetExtensionByPackageName(context.Background(), "org.example.reader")
		if lookupErr == nil && got.ID != 42 {
			lookupErr = errors.New("lookup returned the wrong extension while a writer was active")
		}
		lookupDone <- lookupErr
	}()

	select {
	case lookupErr := <-lookupDone:
		if lookupErr != nil {
			_ = writer.Rollback()
			t.Fatalf("read-only extension lookup failed while another writer held its transaction: %v", lookupErr)
		}
	case <-time.After(time.Second):
		// Release the writer before failing so a regression to BEGIN IMMEDIATE
		// does not leave the lookup goroutine blocked until SQLite's busy timeout.
		_ = writer.Rollback()
		<-lookupDone
		t.Fatal("read-only extension lookup waited for SQLite's writer lock")
	}

	if err := writer.Rollback(); err != nil {
		t.Fatalf("rollback writer transaction: %v", err)
	}
}
