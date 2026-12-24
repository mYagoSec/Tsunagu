package sync

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/repository"
)

// This fixture models the future repository-scoped identity contract without
// registering or applying a production migration.
func newCompositeRepositoryArchiveSyncer(t *testing.T) (*Syncer, *sql.DB) {
	t.Helper()
	conn, err := db.OpenRaw(filepath.Join(t.TempDir(), "repository-identity.db"))
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = conn.Close() })

	statements := []string{
		`CREATE TABLE repositories (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			index_url TEXT NOT NULL,
			name TEXT,
			content_type TEXT NOT NULL DEFAULT 'manga',
			added_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			last_synced_at TIMESTAMP,
			repository_key TEXT NOT NULL UNIQUE,
			archived_at TIMESTAMP
		)`,
		`CREATE TABLE extensions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			runtime_id TEXT NOT NULL UNIQUE,
			repository_id INTEGER NOT NULL,
			package_name TEXT NOT NULL,
			name TEXT NOT NULL,
			version TEXT NOT NULL,
			content_type TEXT NOT NULL,
			lang TEXT NOT NULL,
			icon_url TEXT,
			icon_local_path TEXT,
			apk_url TEXT NOT NULL DEFAULT '',
			jar_url TEXT,
			jar_path TEXT,
			installed BOOLEAN NOT NULL DEFAULT FALSE,
			enabled BOOLEAN NOT NULL DEFAULT TRUE,
			discovered_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			installed_at TIMESTAMP,
			installed_version TEXT,
			needs_update BOOLEAN NOT NULL DEFAULT FALSE,
			is_nsfw BOOLEAN NOT NULL DEFAULT FALSE,
			supports_latest BOOLEAN NOT NULL DEFAULT TRUE,
			source_id INTEGER NOT NULL DEFAULT 0,
			base_url TEXT NOT NULL DEFAULT '',
			UNIQUE(repository_id, package_name)
		)`,
		`CREATE TABLE extension_source_variants (
			repository_key TEXT,
			package_name TEXT NOT NULL,
			source_id INTEGER NOT NULL,
			extension_id INTEGER,
			name TEXT NOT NULL DEFAULT '',
			lang TEXT NOT NULL DEFAULT 'all',
			icon_url TEXT,
			content_type TEXT NOT NULL DEFAULT 'manga',
			supports_latest BOOLEAN NOT NULL DEFAULT TRUE,
			base_url TEXT NOT NULL DEFAULT '',
			is_preferred BOOLEAN NOT NULL DEFAULT FALSE,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			available BOOLEAN NOT NULL DEFAULT TRUE,
			PRIMARY KEY(repository_key, package_name, source_id)
		)`,
		`CREATE UNIQUE INDEX idx_extension_source_variants_unknown_identity
			ON extension_source_variants(package_name, source_id)
			WHERE repository_key IS NULL`,
	}
	for _, statement := range statements {
		if _, err := conn.Exec(statement); err != nil {
			t.Fatalf("create composite identity fixture: %v\n%s", err, statement)
		}
	}

	return New(conn, sqlcgen.New(conn), filepath.Join(t.TempDir(), "cache"), filepath.Join(t.TempDir(), "media")), conn
}

func compositeArchiveScalar[T any](t *testing.T, conn *sql.DB, query string, args ...any) T {
	t.Helper()
	var value T
	if err := conn.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return value
}

func TestCompositeRepositoryArchiveReaddPreservesExtensionAndVariantIdentity(t *testing.T) {
	ctx := context.Background()
	s, conn := newCompositeRepositoryArchiveSyncer(t)

	originalURL := "https://old-user:old-secret@EXAMPLE.com:443/index.min.json#display"
	readdedURL := "https://new-user:new-secret@example.COM/index.min.json"
	repoA, err := s.ensureRepository(ctx, originalURL, "Repository A", "manga")
	if err != nil {
		t.Fatalf("create repository A: %v", err)
	}
	repoB, err := s.ensureRepository(ctx, "https://repo-b.example/index.min.json", "Repository B", "manga")
	if err != nil {
		t.Fatalf("create repository B: %v", err)
	}

	const packageName = "org.example.shared"
	const sourceID = int64(777)
	extensionParams := func(repositoryID int64, name, version, apkURL string) sqlcgen.UpsertExtensionParams {
		return sqlcgen.UpsertExtensionParams{
			RepositoryID: repositoryID,
			PackageName:  packageName,
			Name:         name,
			Version:      version,
			ContentType:  "manga",
			Lang:         "en",
			ApkUrl:       apkURL,
		}
	}
	extA, err := s.q.UpsertExtension(ctx, extensionParams(repoA.ID, "Reader A", "1.0", "https://repo-a.example/reader.apk"))
	if err != nil {
		t.Fatalf("insert repository A extension: %v", err)
	}
	extB, err := s.q.UpsertExtension(ctx, extensionParams(repoB.ID, "Reader B", "1.0", "https://repo-b.example/reader.apk"))
	if err != nil {
		t.Fatalf("insert same package in repository B: %v", err)
	}
	if extA.ID == extB.ID || extA.RuntimeID == "" || extB.RuntimeID == "" || extA.RuntimeID == extB.RuntimeID {
		t.Fatalf("repository-scoped extension identities collided: A=%+v B=%+v", extA, extB)
	}

	const installedArtifact = "/cache/reader-a-1.0.apk"
	if _, err := conn.ExecContext(ctx, `
		UPDATE extensions
		SET installed = TRUE, jar_path = ?, installed_version = version, installed_at = CURRENT_TIMESTAMP
		WHERE id = ?
	`, installedArtifact, extA.ID); err != nil {
		t.Fatalf("mark repository A extension installed: %v", err)
	}

	for _, ext := range []struct {
		row  sqlcgen.Extension
		name string
	}{
		{row: extA, name: "Reader A source"},
		{row: extB, name: "Reader B source"},
	} {
		if err := s.q.UpsertExtensionSourceVariant(ctx, sqlcgen.ExtensionSourceVariant{
			PackageName: packageName,
			SourceID:    sourceID,
			ExtensionID: sql.NullInt64{Int64: ext.row.ID, Valid: true},
			Name:        ext.name,
			Lang:        "en",
			ContentType: "manga",
			IsPreferred: true,
		}); err != nil {
			t.Fatalf("insert source variant for extension %d: %v", ext.row.ID, err)
		}
	}

	if err := s.DeleteRepository(ctx, repoA.ID); err != nil {
		t.Fatalf("archive repository A: %v", err)
	}
	if _, err := s.q.GetRepository(ctx, repoA.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("archived repository remained active: %v", err)
	}
	if count := compositeArchiveScalar[int](t, conn,
		"SELECT COUNT(*) FROM extensions WHERE package_name = ? AND repository_id IN (?, ?)",
		packageName, repoA.ID, repoB.ID); count != 2 {
		t.Fatalf("archive removed or merged extension rows: %d", count)
	}

	repoAAgain, err := s.ensureRepository(ctx, readdedURL, "Repository A renamed", "manga")
	if err != nil {
		t.Fatalf("reactivate repository A: %v", err)
	}
	if repoAAgain.ID != repoA.ID || repoAAgain.IndexUrl != readdedURL {
		t.Fatalf("canonical re-add did not reuse/update repository A: before=%+v after=%+v", repoA, repoAAgain)
	}
	if err := s.applyRepoIndexForSnapshot(ctx, repoAAgain.ID, readdedURL, []repository.ParsedExtension{{
		PackageName: packageName,
		Name:        "Reader A refreshed",
		VersionName: "2.0",
		ContentType: "manga",
		Lang:        "en",
		ApkURL:      "https://repo-a.example/reader-v2.apk",
	}}); err != nil {
		t.Fatalf("apply repository A index after re-add: %v", err)
	}

	var gotA struct {
		id, repositoryID int64
		runtimeID, name, version, jarPath, installedVersion string
		installed bool
	}
	if err := conn.QueryRowContext(ctx, `
		SELECT id, repository_id, runtime_id, name, version, jar_path, installed, installed_version
		FROM extensions WHERE repository_id = ? AND package_name = ?
	`, repoA.ID, packageName).Scan(
		&gotA.id, &gotA.repositoryID, &gotA.runtimeID, &gotA.name, &gotA.version,
		&gotA.jarPath, &gotA.installed, &gotA.installedVersion,
	); err != nil {
		t.Fatalf("read re-added repository A extension: %v", err)
	}
	if gotA.id != extA.ID || gotA.repositoryID != repoA.ID || gotA.runtimeID != extA.RuntimeID ||
		gotA.name != "Reader A refreshed" || gotA.version != "2.0" ||
		gotA.jarPath != installedArtifact || !gotA.installed || gotA.installedVersion != "1.0" {
		t.Fatalf("re-add changed local extension/install identity unexpectedly: %+v", gotA)
	}

	var gotB struct {
		id, repositoryID int64
		runtimeID, name, version string
	}
	if err := conn.QueryRowContext(ctx, `
		SELECT id, repository_id, runtime_id, name, version
		FROM extensions WHERE repository_id = ? AND package_name = ?
	`, repoB.ID, packageName).Scan(
		&gotB.id, &gotB.repositoryID, &gotB.runtimeID, &gotB.name, &gotB.version,
	); err != nil {
		t.Fatalf("read repository B extension: %v", err)
	}
	if gotB.id != extB.ID || gotB.repositoryID != repoB.ID || gotB.runtimeID != extB.RuntimeID ||
		gotB.name != "Reader B" || gotB.version != "1.0" {
		t.Fatalf("repository A re-add touched repository B's extension: %+v", gotB)
	}

	for _, want := range []struct {
		extensionID int64
		name        string
	}{
		{extA.ID, "Reader A source"},
		{extB.ID, "Reader B source"},
	} {
		variant, err := s.q.GetExtensionSourceVariantByExtensionID(ctx, want.extensionID, sourceID)
		if err != nil {
			t.Fatalf("read variant for extension %d: %v", want.extensionID, err)
		}
		if variant.Name != want.name || !variant.RepositoryKey.Valid {
			t.Fatalf("source variant for extension %d lost its owner: %+v", want.extensionID, variant)
		}
	}
	if count := compositeArchiveScalar[int](t, conn,
		"SELECT COUNT(*) FROM extension_source_variants WHERE package_name = ? AND source_id = ?",
		packageName, sourceID); count != 2 {
		t.Fatalf("repository-scoped source variants collapsed: %d, want 2", count)
	}
}


func TestExtensionForSourceVariantKeepsRepositoryAndSelectedVariant(t *testing.T) {
	ctx := context.Background()
	s, _ := newCompositeRepositoryArchiveSyncer(t)

	repoA, err := s.ensureRepository(ctx, "https://repo-a.example/index.min.json", "Repository A", "manga")
	if err != nil {
		t.Fatal(err)
	}
	repoB, err := s.ensureRepository(ctx, "https://repo-b.example/index.min.json", "Repository B", "manga")
	if err != nil {
		t.Fatal(err)
	}
	const packageName = "org.example.shared"
	extA, err := s.q.UpsertExtension(ctx, sqlcgen.UpsertExtensionParams{
		RepositoryID: repoA.ID, PackageName: packageName, Name: "Reader A",
		Version: "1.0", ContentType: "manga", Lang: "en",
	})
	if err != nil {
		t.Fatal(err)
	}
	extB, err := s.q.UpsertExtension(ctx, sqlcgen.UpsertExtensionParams{
		RepositoryID: repoB.ID, PackageName: packageName, Name: "Reader B",
		Version: "1.0", ContentType: "manga", Lang: "en",
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, variant := range []sqlcgen.ExtensionSourceVariant{
		{
			PackageName: packageName, SourceID: 777,
			ExtensionID: sql.NullInt64{Int64: extA.ID, Valid: true},
			Name: "Reader A Portuguese", Lang: "pt-BR", ContentType: "manga",
			SupportsLatest: true, BaseUrl: "https://repo-a.example/pt",
		},
		{
			PackageName: packageName, SourceID: 777,
			ExtensionID: sql.NullInt64{Int64: extB.ID, Valid: true},
			Name: "Reader B English", Lang: "en", ContentType: "manga",
			SupportsLatest: false, BaseUrl: "https://repo-b.example/en",
		},
	} {
		if err := s.q.UpsertExtensionSourceVariant(ctx, variant); err != nil {
			t.Fatalf("persist source variant for extension %d: %v", variant.ExtensionID.Int64, err)
		}
	}

	for _, want := range []struct {
		extensionID    int64
		name           string
		lang           string
		supportsLatest bool
		baseURL        string
	}{
		{extensionID: extA.ID, name: "Reader A", lang: "pt-BR", supportsLatest: true, baseURL: "https://repo-a.example/pt"},
		{extensionID: extB.ID, name: "Reader B", lang: "en", supportsLatest: false, baseURL: "https://repo-b.example/en"},
	} {
		got, err := s.extensionForSourceVariant(ctx, want.extensionID, 777)
		if err != nil {
			t.Fatalf("resolve source variant for extension %d: %v", want.extensionID, err)
		}
		if got.ID != want.extensionID || got.PackageName != packageName ||
			got.SourceID != 777 || got.Lang != want.lang ||
			got.SupportsLatest != want.supportsLatest || got.BaseUrl != want.baseURL {
			t.Errorf("resolved source variant for extension %d = %+v", want.extensionID, got)
		}
	}

	if _, err := s.extensionForSourceVariant(ctx, extA.ID, 999); err == nil {
		t.Fatal("unknown source variant was accepted for extension A")
	}
}
