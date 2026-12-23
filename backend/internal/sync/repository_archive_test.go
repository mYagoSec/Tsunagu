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
	"tsunagu/backend/internal/repository"
)


func mustRepositoryExec(t *testing.T, conn *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func repositoryScalar[T any](t *testing.T, conn *sql.DB, query string, args ...any) T {
	t.Helper()
	var value T
	if err := conn.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return value
}

func newRepositoryTestSyncer(t *testing.T) (*Syncer, *sql.DB) {
	t.Helper()
	conn, err := db.Open(filepath.Join(t.TempDir(), "repositories.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return New(conn, sqlcgen.New(conn), filepath.Join(t.TempDir(), "cache"), filepath.Join(t.TempDir(), "media")), conn
}

func TestEnsureRepositoryReusesCanonicalKeyAndReactivatesArchivedRow(t *testing.T) {
	s, conn := newRepositoryTestSyncer(t)
	ctx := context.Background()

	first, err := s.ensureRepository(ctx, "https://old-user:old-secret@EXAMPLE.com:443/index.min.json#display", "Example", "manga")
	if err != nil {
		t.Fatalf("create first repository: %v", err)
	}
	if first.ID == 0 {
		t.Fatal("created repository has no local ID")
	}

	if err := s.DeleteRepository(ctx, first.ID); err != nil {
		t.Fatalf("archive repository: %v", err)
	}
	if rows, err := s.q.ListRepositories(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("archived repository remained in active list: %d rows, %v", len(rows), err)
	}

	reactivated, err := s.ensureRepository(ctx, "https://new-user:new-secret@example.COM/index.min.json", "Renamed in request", "manga")
	if err != nil {
		t.Fatalf("reactivate canonical repository: %v", err)
	}
	if reactivated.ID != first.ID {
		t.Fatalf("reactivation created row %d, want original row %d", reactivated.ID, first.ID)
	}
	if got := repositoryScalar[string](t, conn, "SELECT index_url FROM repositories WHERE id = ?", first.ID); got != "https://example.COM/index.min.json" {
		t.Fatalf("reactivation did not refresh the stored URL: %q", got)
	}
	if count := repositoryScalar[int](t, conn, "SELECT COUNT(*) FROM repositories"); count != 1 {
		t.Fatalf("canonical re-add created %d repository rows, want 1", count)
	}
	if archived := repositoryScalar[int](t, conn, "SELECT COUNT(*) FROM repositories WHERE id = ? AND archived_at IS NOT NULL", first.ID); archived != 0 {
		t.Fatalf("reactivated repository still has archived_at set")
	}
	if rows, err := s.q.ListRepositories(ctx); err != nil || len(rows) != 1 || rows[0].ID != first.ID {
		t.Fatalf("reactivated repository missing from active list: %+v, %v", rows, err)
	}

	different, err := s.ensureRepository(ctx, "https://example.com/other/index.min.json?token=two", "Different", "manga")
	if err != nil {
		t.Fatalf("create distinct repository: %v", err)
	}
	if different.ID == first.ID {
		t.Fatal("different path/query was merged into existing repository")
	}
}

func TestDeleteRepositoryArchivesWithoutMovingInstalledExtensionsOrSources(t *testing.T) {
	s, conn := newRepositoryTestSyncer(t)
	ctx := context.Background()
	repo, err := s.ensureRepository(ctx, "https://repo.example/index.min.json", "Example", "manga")
	if err != nil {
		t.Fatal(err)
	}
	mustRepositoryExec(t, conn, `INSERT INTO extensions
		(id, repository_id, package_name, name, version, content_type, lang, apk_url, jar_path, installed, installed_version)
		VALUES (42, ?, 'org.example.reader', 'Reader', '2.0', 'manga', 'en',
		        'https://repo.example/reader.apk', '/cache/reader-2.0.apk', TRUE, '2.0')`, repo.ID)
	mustRepositoryExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title)
		VALUES (7, 'Reader', '/title/7', 'manga', 'Saved title')`)
	mustRepositoryExec(t, conn, `INSERT INTO media_sources
		(id, media_id, kind, extension_id, extension_name, package_name, external_id, title, priority)
		VALUES (77, 7, 'extension', 42, 'Reader', 'org.example.reader', '/title/7', 'Saved title', 0)`)

	if exts, err := s.q.ListExtensionsByRepository(ctx, repo.ID); err != nil || len(exts) != 1 {
		t.Fatalf("fixture extension not listed before archive: %d, %v", len(exts), err)
	}
	if err := s.DeleteRepository(ctx, repo.ID); err != nil {
		t.Fatalf("archive repository: %v", err)
	}
	if archived := repositoryScalar[int](t, conn, "SELECT COUNT(*) FROM repositories WHERE id = ? AND archived_at IS NOT NULL", repo.ID); archived != 1 {
		t.Fatal("repository row was not archived")
	}
	var owner int64
	var installed bool
	var jarPath sql.NullString
	if err := conn.QueryRowContext(ctx, "SELECT repository_id, installed, jar_path FROM extensions WHERE id = 42").Scan(&owner, &installed, &jarPath); err != nil {
		t.Fatal(err)
	}
	if owner != repo.ID || !installed || !jarPath.Valid || jarPath.String != "/cache/reader-2.0.apk" {
		t.Fatalf("archive changed installed extension ownership/state: repo=%d installed=%v jar=%+v", owner, installed, jarPath)
	}
	var sourceExtension sql.NullInt64
	var sourceRemoved sql.NullTime
	if err := conn.QueryRowContext(ctx, "SELECT extension_id, extension_removed_at FROM media_sources WHERE id = 77").Scan(&sourceExtension, &sourceRemoved); err != nil {
		t.Fatal(err)
	}
	if !sourceExtension.Valid || sourceExtension.Int64 != 42 || sourceRemoved.Valid {
		t.Fatalf("archive detached or marked saved source unavailable: extension=%+v removed=%+v", sourceExtension, sourceRemoved)
	}
	if exts, err := s.q.ListExtensionsByRepository(ctx, repo.ID); err != nil || len(exts) != 0 {
		t.Fatalf("archived repository still appears in catalog: %d, %v", len(exts), err)
	}
	installedExtensions, err := s.q.ListInstalledExtensions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundInstalled := false
	for _, ext := range installedExtensions {
		if ext.ID == 42 {
			foundInstalled = true
			break
		}
	}
	if !foundInstalled {
		t.Fatal("installed extension disappeared from installed-extension list after archive")
	}
	if err := s.DeleteRepository(ctx, repo.ID); err != nil {
		t.Fatalf("repeated archive should be idempotent: %v", err)
	}
}

func TestDeleteRepositoryRefusesToArchiveSideloadNamespace(t *testing.T) {
	s, conn := newRepositoryTestSyncer(t)
	ctx := context.Background()
	repo, err := s.getOrCreateSideloadRepo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRepository(ctx, repo.ID); err == nil {
		t.Fatal("Sideloaded namespace was archived")
	}
	if archived := repositoryScalar[int](t, conn, "SELECT COUNT(*) FROM repositories WHERE id = ? AND archived_at IS NOT NULL", repo.ID); archived != 0 {
		t.Fatal("rejected sideload archive changed archived_at")
	}
}

func TestSyncFetchedRepositorySkipsIndexAfterRepositoryIsArchived(t *testing.T) {
	s, conn := newRepositoryTestSyncer(t)
	ctx := context.Background()
	repo, err := s.ensureRepository(ctx, "https://stale.example/index.min.json", "Stale", "manga")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRepository(ctx, repo.ID); err != nil {
		t.Fatal(err)
	}

	parsed := []repository.ParsedExtension{{
		PackageName: "org.example.stale",
		Name:        "Stale extension",
		VersionName: "1.0",
		ContentType: "manga",
		Lang:        "en",
		ApkURL:      "https://stale.example/stale.apk",
	}}
	if _, err := s.syncFetchedRepository(ctx, repo, parsed); err == nil {
		t.Fatal("stale index apply succeeded after repository was archived")
	}
	if count := repositoryScalar[int](t, conn, "SELECT COUNT(*) FROM extensions WHERE repository_id = ?", repo.ID); count != 0 {
		t.Fatalf("stale index apply wrote %d extension rows after archive", count)
	}
	if archived := repositoryScalar[int](t, conn, "SELECT COUNT(*) FROM repositories WHERE id = ? AND archived_at IS NOT NULL", repo.ID); archived != 1 {
		t.Fatal("stale index apply changed archive state")
	}
}

func TestSyncFetchedRepositorySkipsOldCredentialsAfterCanonicalReactivation(t *testing.T) {
	s, conn := newRepositoryTestSyncer(t)
	ctx := context.Background()
	oldURL := "https://old-user:old-secret@repo.example/index.min.json#old"
	newURL := "https://new-user:new-secret@REPO.example:443/index.min.json#new"
	first, err := s.ensureRepository(ctx, oldURL, "Repository", "manga")
	if err != nil {
		t.Fatal(err)
	}
	current, err := s.ensureRepository(ctx, newURL, "Repository", "manga")
	if err != nil {
		t.Fatal(err)
	}
	if current.ID != first.ID {
		t.Fatalf("canonical reactivation changed local row from %d to %d", first.ID, current.ID)
	}
	if current.IndexUrl != newURL {
		t.Fatalf("current URL = %q, want refreshed credential URL %q", current.IndexUrl, newURL)
	}

	stale := []repository.ParsedExtension{{
		PackageName: "org.example.stale.credentials",
		Name:        "Stale credential extension",
		VersionName: "1.0",
		ContentType: "manga",
		Lang:        "en",
		ApkURL:      "https://repo.example/stale.apk",
	}}
	if _, err := s.syncFetchedRepository(ctx, first, stale); err == nil {
		t.Fatal("stale index result fetched with old credentials was applied")
	}
	if count := repositoryScalar[int](t, conn, "SELECT COUNT(*) FROM extensions WHERE repository_id = ?", first.ID); count != 0 {
		t.Fatalf("stale credential fetch inserted %d extension rows", count)
	}
}


func TestApplyRepoIndexDoesNotWriteAfterArchiveAndWorksAfterReactivation(t *testing.T) {
	s, conn := newRepositoryTestSyncer(t)
	ctx := context.Background()
	repo, err := s.ensureRepository(ctx, "https://sync.example/index.min.json", "Sync", "manga")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRepository(ctx, repo.ID); err != nil {
		t.Fatal(err)
	}

	index := []repository.ParsedExtension{{
		PackageName: "org.example.archived.sync",
		Name: "Archived Sync Extension",
		VersionName: "1.0",
		Lang: "en",
		ApkURL: "https://sync.example/extension.apk",
	}}
	if err := s.applyRepoIndex(ctx, repo.ID, index); !errors.Is(err, ErrRepositoryArchived) {
		t.Fatalf("stale sync apply error = %v, want ErrRepositoryArchived", err)
	}
	if count := repositoryScalar[int](t, conn, "SELECT COUNT(*) FROM extensions WHERE package_name = 'org.example.archived.sync'"); count != 0 {
		t.Fatalf("stale sync wrote %d extension rows after archive", count)
	}

	reactivated, err := s.ensureRepository(ctx, "https://sync.example/index.min.json", "Sync", "manga")
	if err != nil {
		t.Fatal(err)
	}
	if reactivated.ID != repo.ID {
		t.Fatalf("reactivation changed repository ID from %d to %d", repo.ID, reactivated.ID)
	}
	if err := s.applyRepoIndex(ctx, reactivated.ID, index); err != nil {
		t.Fatalf("apply index after reactivation: %v", err)
	}
	if count := repositoryScalar[int](t, conn, "SELECT COUNT(*) FROM extensions WHERE package_name = 'org.example.archived.sync' AND repository_id = ?", repo.ID); count != 1 {
		t.Fatalf("reactivated sync wrote %d extension rows, want 1", count)
	}
}
