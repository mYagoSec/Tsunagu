package db

import (
	"path/filepath"
	"strings"
	"testing"

	"tsunagu/backend/internal/repository"
)

func TestRepositoryIdentityFoundationMigrationBackfillsAndIsIdempotent(t *testing.T) {
	db := openAt(t, filepath.Join(t.TempDir(), "repository-identity-foundation.db"), "0040_require_source_package_provenance.sql")
	mustExec(t, db, `INSERT INTO repositories (id, index_url, name) VALUES
		(11, 'https://account:secret@EXAMPLE.com:443/index.min.json#display', 'Example'),
		(12, 'local:sideload', 'Sideloaded')`)

	if err := migrate(db); err != nil {
		t.Fatalf("apply repository identity foundation: %v", err)
	}

	wantRemote, err := repository.RepositoryIdentityKey("https://example.com/index.min.json")
	if err != nil {
		t.Fatal(err)
	}
	if got := scalar[string](t, db, "SELECT repository_key FROM repositories WHERE id = 11"); got != wantRemote {
		t.Fatalf("remote repository key = %q, want %q", got, wantRemote)
	}
	if got := scalar[string](t, db, "SELECT repository_key FROM repositories WHERE id = 12"); got != repository.SideloadRepositoryKey {
		t.Fatalf("sideload repository key = %q, want %q", got, repository.SideloadRepositoryKey)
	}
	if archived := scalar[int](t, db, "SELECT COUNT(*) FROM repositories WHERE archived_at IS NOT NULL"); archived != 0 {
		t.Fatalf("migration unexpectedly archived %d repositories", archived)
	}
	if index := scalar[int](t, db, `SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'index' AND name = 'idx_repositories_repository_key'`); index != 1 {
		t.Fatal("unique repository identity index was not created")
	}

	if err := migrate(db); err != nil {
		t.Fatalf("second startup migration pass: %v", err)
	}
	if applied := scalar[int](t, db, "SELECT COUNT(*) FROM schema_migrations WHERE name = '0041_repository_identity_foundation.sql'"); applied != 1 {
		t.Fatalf("migration recorded %d times, want exactly once", applied)
	}
	if count := scalar[int](t, db, "SELECT COUNT(*) FROM repositories"); count != 2 {
		t.Fatalf("repository count after repeated startup = %d, want 2", count)
	}
}

func TestRepositoryIdentityFoundationMigrationRollsBackCanonicalCollision(t *testing.T) {
	db := openAt(t, filepath.Join(t.TempDir(), "repository-identity-collision.db"), "0040_require_source_package_provenance.sql")
	mustExec(t, db, `INSERT INTO repositories (id, index_url, name) VALUES
		(11, 'https://EXAMPLE.com:443/index.min.json', 'First'),
		(12, 'https://example.com/index.min.json#second', 'Second')`)

	if err := migrate(db); err == nil {
		t.Fatal("canonical duplicate repository URLs unexpectedly passed migration")
	} else if !strings.Contains(err.Error(), "repository identity collision") {
		t.Fatalf("canonical collision diagnostic = %v, want both conflicting row identities", err)
	}
	if column := scalar[int](t, db, `SELECT COUNT(*) FROM pragma_table_info('repositories') WHERE name = 'repository_key'`); column != 0 {
		t.Fatal("failed repository identity migration left repository_key column behind")
	}
	if column := scalar[int](t, db, `SELECT COUNT(*) FROM pragma_table_info('repositories') WHERE name = 'archived_at'`); column != 0 {
		t.Fatal("failed repository identity migration left archived_at column behind")
	}
	if applied := scalar[int](t, db, "SELECT COUNT(*) FROM schema_migrations WHERE name = '0041_repository_identity_foundation.sql'"); applied != 0 {
		t.Fatal("failed repository identity migration was marked as applied")
	}
	if count := scalar[int](t, db, "SELECT COUNT(*) FROM repositories"); count != 2 {
		t.Fatalf("collision rollback changed repository count to %d, want 2", count)
	}
}
