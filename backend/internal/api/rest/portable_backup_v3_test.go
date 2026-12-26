package rest

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/backup"
	"tsunagu/backend/internal/backup/mihonpb"
	dbpkg "tsunagu/backend/internal/db"
	"tsunagu/backend/internal/repository"
)

func openPortableBackupDB(t *testing.T) *sql.DB {
	t.Helper()
	conn, err := dbpkg.Open(filepath.Join(t.TempDir(), "portable-backup.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func mustPortableExec(t *testing.T, conn *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := conn.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func insertPortableRepository(t *testing.T, conn *sql.DB, id int64, url, name string) string {
	t.Helper()
	key, err := repository.RepositoryIdentityKey(url)
	if err != nil {
		t.Fatal(err)
	}
	mustPortableExec(t, conn, "INSERT INTO repositories (id, index_url, name, content_type, repository_key) VALUES (?, ?, ?, 'manga', ?)", id, url, name, key)
	return key
}

func insertPortableExtension(t *testing.T, conn *sql.DB, id, repositoryID, sourceID int64, pkg, apkURL string) {
	t.Helper()
	mustPortableExec(t, conn, "INSERT INTO extensions (id, repository_id, package_name, name, version, content_type, lang, apk_url, installed, enabled, source_id, base_url) VALUES (?, ?, ?, ?, '1.0', 'manga', 'en', ?, TRUE, TRUE, ?, 'https://example.invalid/')", id, repositoryID, pkg, pkg, apkURL, sourceID)
}

func TestPortableRepositoryRestoreUsesCanonicalKeyAndReactivatesRow(t *testing.T) {
	conn := openPortableBackupDB(t)
	ctx := context.Background()
	indexURL := "https://repo.example/index.min.json"
	key := insertPortableRepository(t, conn, 1, indexURL, "Before")
	mustPortableExec(t, conn, "UPDATE repositories SET archived_at = CURRENT_TIMESTAMP WHERE id = 1")

	archiveURL := "https://token:secret@REPO.example:443/index.min.json#ignored"
	id, err := ensurePortableRepository(ctx, conn, backup.MokuArchiveRepositoryInfo{RepositoryKey: key, IndexURL: archiveURL, Name: "Restored", ContentType: "manga"})
	if err != nil {
		t.Fatal(err)
	}
	if id != 1 {
		t.Fatalf("restored repository id = %d, want existing row 1", id)
	}
	var storedURL, storedName string
	var archivedAt sql.NullString
	if err := conn.QueryRowContext(ctx, "SELECT index_url, name, archived_at FROM repositories WHERE id = 1").Scan(&storedURL, &storedName, &archivedAt); err != nil {
		t.Fatal(err)
	}
	if storedURL != indexURL {
		t.Fatalf("canonical match overwrote existing URL: %q", storedURL)
	}
	if storedName != "Restored" || archivedAt.Valid {
		t.Fatalf("repository metadata/reactivation = name %q archived %v", storedName, archivedAt)
	}
	if _, err := ensurePortableRepository(ctx, conn, backup.MokuArchiveRepositoryInfo{
		RepositoryKey: "repo:v1:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		IndexURL: indexURL, Name: "Bad", ContentType: "manga",
	}); err == nil {
		t.Fatal("expected a mismatched repository key to be rejected")
	}
}

func TestPortableBackupExportsOnlyVerifiableSourceProvenance(t *testing.T) {
	conn := openPortableBackupDB(t)
	indexURL := "https://repo.example/index.min.json"
	key := insertPortableRepository(t, conn, 1, indexURL, "Repository")
	insertPortableExtension(t, conn, 10, 1, 404, "org.example.reader", "https://repo.example/reader.apk")
	mustPortableExec(t, conn, "INSERT INTO media (id, extension_name, external_id, content_type, title, added_at) VALUES (1, 'Reader', '/series/a', 'manga', 'Series A', CURRENT_TIMESTAMP), (2, 'Unknown Reader', '/series/unknown', 'manga', 'Unknown', CURRENT_TIMESTAMP), (3, 'Legacy Reader', '/series/legacy', 'manga', 'Legacy', CURRENT_TIMESTAMP)")
	mustPortableExec(t, conn, "INSERT INTO media_sources (id, media_id, kind, extension_id, extension_name, package_name, external_id, title, priority, legacy_source_id) VALUES (100, 1, 'extension', 10, 'Reader', 'org.example.reader', '/series/a', 'Series A', 0, 404), (101, 2, 'extension', NULL, 'Unknown Reader', 'org.example.unknown', '/series/unknown', 'Unknown', 0, 405), (102, 3, 'extension', NULL, 'Legacy Reader', '', '/series/legacy', 'Legacy', 0, 406)")

	library := &mihonpb.Backup{Manga: []*mihonpb.BackupManga{
		{Source: 404, Url: "/series/a", Title: "Series A"},
		{Source: 405, Url: "/series/unknown", Title: "Unknown"},
		{Source: 406, Url: "/series/legacy", Title: "Legacy"},
	}}
	repositories, err := exportPortableRepositories(context.Background(), conn)
	if err != nil {
		t.Fatal(err)
	}
	if len(repositories) != 1 || repositories[0].RepositoryKey != key {
		t.Fatalf("portable repositories = %+v", repositories)
	}
	extensions, err := exportPortableExtensions(context.Background(), conn, t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(extensions) != 1 || extensions[0].RepositoryKey != key {
		t.Fatalf("portable extensions = %+v", extensions)
	}
	variants, err := exportPortableSourceVariants(context.Background(), conn)
	if err != nil {
		t.Fatal(err)
	}
	if len(variants) == 0 || variants[0].RepositoryKey != key {
		t.Fatalf("portable source variants = %+v", variants)
	}
	provenance, err := exportPortableSourceProvenance(context.Background(), conn, library)
	if err != nil {
		t.Fatal(err)
	}
	if len(provenance) != 1 || provenance[0].RepositoryKey != key || provenance[0].PackageName != "org.example.reader" || provenance[0].URL != "/series/a" {
		t.Fatalf("exported provenance should contain only the demonstrable owner: %+v", provenance)
	}
}

func TestPortableSourceProvenanceRestoreDetachesForeignExtensionOwner(t *testing.T) {
	conn := openPortableBackupDB(t)
	keyA := insertPortableRepository(t, conn, 1, "https://repo-a.example/index.json", "Repo A")
	insertPortableRepository(t, conn, 2, "https://repo-b.example/index.json", "Repo B")
	insertPortableExtension(t, conn, 20, 2, 503, "org.example.moved", "https://repo-b.example/moved.apk")
	mustPortableExec(t, conn, "INSERT INTO media (id, extension_name, external_id, content_type, title) VALUES (1, 'Moved', '/series/moved', 'manga', 'Moved'), (2, 'Detached', '/series/detached', 'manga', 'Detached'), (3, 'Unknown', '/series/unknown', 'manga', 'Unknown')")
	mustPortableExec(t, conn, "INSERT INTO media_sources (id, media_id, kind, extension_id, extension_name, package_name, external_id, title, priority, legacy_source_id) VALUES (100, 1, 'extension', 20, 'Moved', 'org.example.moved', '/series/moved', 'Moved', 0, 503), (101, 2, 'extension', NULL, 'Detached', '', '/series/detached', 'Detached', 0, 504), (102, 3, 'extension', NULL, 'Unknown', '', '/series/unknown', 'Unknown', 0, 505)")
	mustPortableExec(t, conn, "UPDATE media_sources SET repository_key = NULL, repository_name = NULL WHERE id = 100")

	archive := &backup.MokuArchive{
		Manifest: backup.MokuArchiveManifest{Version: 3},
		SourceProvenance: []backup.MokuArchiveSourceProvenance{
			{SourceID: 503, URL: "/series/moved", PackageName: "org.example.moved", RepositoryKey: keyA, RepositoryName: "Repo A", ExtensionName: "Moved"},
			{SourceID: 504, URL: "/series/detached", PackageName: "org.example.detached", RepositoryKey: keyA, RepositoryName: "Repo A", ExtensionName: "Detached"},
		},
	}
	warnings := restorePortableSourceProvenance(context.Background(), conn, archive)
	if len(warnings) != 0 {
		t.Fatalf("provenance restore warnings: %v", warnings)
	}
	var sourceKey, packageName string
	var extensionID sql.NullInt64
	if err := conn.QueryRowContext(context.Background(), "SELECT repository_key, package_name, extension_id FROM media_sources WHERE id = 100").Scan(&sourceKey, &packageName, &extensionID); err != nil {
		t.Fatal(err)
	}
	if sourceKey != keyA || packageName != "org.example.moved" || extensionID.Valid {
		t.Fatalf("foreign extension should be detached but historical provenance retained: key=%q package=%q extension=%+v", sourceKey, packageName, extensionID)
	}
	if err := conn.QueryRowContext(context.Background(), "SELECT repository_key, package_name FROM media_sources WHERE id = 101").Scan(&sourceKey, &packageName); err != nil {
		t.Fatal(err)
	}
	if sourceKey != keyA || packageName != "org.example.detached" {
		t.Fatalf("detached source provenance = %q/%q", sourceKey, packageName)
	}
	var unknownKey sql.NullString
	if err := conn.QueryRowContext(context.Background(), "SELECT repository_key FROM media_sources WHERE id = 102").Scan(&unknownKey); err != nil {
		t.Fatal(err)
	}
	if unknownKey.Valid {
		t.Fatalf("unmatched Mihon orphan acquired invented provenance %q", unknownKey.String)
	}
}

func TestPortableSourceVariantRestoreKeepsRepositorySnapshotAndBlocksConflict(t *testing.T) {
	conn := openPortableBackupDB(t)
	keyA := insertPortableRepository(t, conn, 1, "https://repo-a.example/index.json", "Repo A")
	keyB := insertPortableRepository(t, conn, 2, "https://repo-b.example/index.json", "Repo B")
	insertPortableExtension(t, conn, 20, 2, 503, "org.example.moved", "https://repo-b.example/moved.apk")
	insertPortableExtension(t, conn, 21, 2, 504, "org.example.conflict", "https://repo-b.example/conflict.apk")
	mustPortableExec(t, conn, "UPDATE extension_source_variants SET repository_key = ? WHERE package_name = 'org.example.moved' AND source_id = 503", keyA)

	archive := &backup.MokuArchive{
		Manifest: backup.MokuArchiveManifest{Version: 3},
		SourceVariants: []backup.MokuArchiveSourceVariantInfo{
			{RepositoryKey: keyA, PackageName: "org.example.moved", SourceID: 503, Name: "Moved", Lang: "pt-BR", ContentType: "manga", IsPreferred: true, Available: true},
			{RepositoryKey: keyA, PackageName: "org.example.detached", SourceID: 505, Name: "Detached", Lang: "en", ContentType: "manga", IsPreferred: false, Available: true},
			{RepositoryKey: keyA, PackageName: "org.example.conflict", SourceID: 504, Name: "Conflict", Lang: "pt-BR", ContentType: "manga", IsPreferred: true, Available: true},
		},
	}
	warnings := restorePortableSourceVariants(context.Background(), conn, archive)
	if len(warnings) != 1 {
		t.Fatalf("expected one foreign-variant conflict warning, got %v", warnings)
	}
	var movedKey string
	var movedExtension sql.NullInt64
	var movedAvailable bool
	if err := conn.QueryRowContext(context.Background(), "SELECT repository_key, extension_id, available FROM extension_source_variants WHERE package_name = 'org.example.moved' AND source_id = 503").Scan(&movedKey, &movedExtension, &movedAvailable); err != nil {
		t.Fatal(err)
	}
	if movedKey != keyA || movedExtension.Valid || movedAvailable {
		t.Fatalf("moved variant should keep repo A snapshot detached/unavailable: key=%q extension=%+v available=%v", movedKey, movedExtension, movedAvailable)
	}
	var detachedKey string
	var detachedExtension sql.NullInt64
	var detachedAvailable bool
	if err := conn.QueryRowContext(context.Background(), "SELECT repository_key, extension_id, available FROM extension_source_variants WHERE package_name = 'org.example.detached' AND source_id = 505").Scan(&detachedKey, &detachedExtension, &detachedAvailable); err != nil {
		t.Fatal(err)
	}
	if detachedKey != keyA || detachedExtension.Valid || detachedAvailable {
		t.Fatalf("detached variant should remain historical only: key=%q extension=%+v available=%v", detachedKey, detachedExtension, detachedAvailable)
	}
	var conflictKey string
	if err := conn.QueryRowContext(context.Background(), "SELECT repository_key FROM extension_source_variants WHERE package_name = 'org.example.conflict' AND source_id = 504").Scan(&conflictKey); err != nil {
		t.Fatal(err)
	}
	if conflictKey != keyB {
		t.Fatalf("foreign variant was reassigned from repo B to repo A: %q", conflictKey)
	}
}
