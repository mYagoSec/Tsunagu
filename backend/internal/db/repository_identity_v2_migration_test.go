package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/repository"
)

// This is deliberately a test-only migration prototype. It starts from the real schema at
// 0040 and exercises the SQLite table rebuild before a production migration is registered.
func TestRepositoryIdentityV2SyntheticSQLiteRebuild(t *testing.T) {
	conn := openAt(t, filepath.Join(t.TempDir(), "repository-identity-v2.db"), "0040_require_source_package_provenance.sql")

	mustExec(t, conn, `INSERT INTO repositories (id, index_url, name) VALUES
		(1, 'https://repo-a.example/index.min.json', 'Repository A'),
		(2, 'https://repo-b.example/index.min.json', 'Repository B'),
		(3, 'local:sideload', 'Sideloaded')`)
	mustExec(t, conn, `INSERT INTO extensions
		(id, repository_id, package_name, name, version, content_type, lang, apk_url, source_id)
	VALUES
		(10, 1, 'org.example.shared', 'Shared A', '1', 'manga', 'en', 'https://repo-a.example/shared.apk', 0),
		(11, 2, 'org.example.independent', 'Independent B', '1', 'manga', 'en', 'https://repo-b.example/independent.apk', 0),
		(12, 3, 'org.example.moved', 'Moved from remote', '1', 'manga', 'en', 'https://repo-a.example/moved.apk', 0),
		(13, 3, 'org.example.local', 'Local sideload', '1', 'manga', 'en', '', 0)`)
	mustExec(t, conn, `INSERT INTO extension_source_variants
		(package_name, source_id, extension_id, name, lang, content_type, supports_latest, base_url, is_preferred, available)
	VALUES
		('org.example.shared', 101, 10, 'Shared A', 'en', 'manga', 1, 'https://a.example', 1, 1),
		('org.example.independent', 202, 11, 'Independent B', 'pt-BR', 'manga', 1, 'https://b.example', 1, 1),
		('org.example.orphan', 303, NULL, 'Orphaned variant', 'pt-BR', 'manga', 1, '', 0, 0),
		('org.example.moved', 404, 12, 'Moved from remote', 'en', 'manga', 1, '', 0, 1),
		('org.example.foreign', 999, 10, 'Mismatched package variant', 'en', 'manga', 1, '', 0, 1)`)

	mustExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title) VALUES
		(1, 'Shared A', '/same-title', 'manga', 'Shared title'),
		(2, 'Unknown import', '/unknown-title', 'manga', 'Unknown provenance'),
		(3, 'Moved from remote', '/moved-title', 'manga', 'Moved extension'),
		(4, 'Local sideload', '/local-title', 'manga', 'Sideload title'),
		(7, 'Mismatched source package', '/mismatched-title', 'manga', 'Mismatched provenance'),
		(14, 'Detached shared source', '/orphan-entry', 'manga', 'Detached shared source')`)
	mustExec(t, conn, `INSERT INTO media_sources
		(id, media_id, kind, extension_id, extension_name, package_name, external_id, title, priority, legacy_source_id)
	VALUES
		(100, 1, 'extension', 10, 'Shared A', 'org.example.shared', '/same-title', 'Shared title', 0, 101),
		(101, 2, 'extension', NULL, 'Unknown import', 'org.example.orphan', '/unknown-title', 'Unknown provenance', 0, 303),
		(102, 3, 'extension', 12, 'Moved from remote', 'org.example.moved', '/moved-title', 'Moved extension', 0, 404),
		(103, 4, 'extension', 13, 'Local sideload', 'org.example.local', '/local-title', 'Sideload title', 0, 505),
		(104, 7, 'extension', 10, 'Shared A', 'org.example.foreign', '/mismatched-title', 'Mismatched provenance', 0, 999),
		(115, 14, 'extension', NULL, 'Detached shared source', 'org.example.shared', '/orphan-entry', 'Detached shared source', 0, 303)`)
	mustExec(t, conn, `INSERT INTO chapters (id, media_id, source_id, external_id, number)
		VALUES (1000, 1, 100, '/chapter-1', 1), (1001, 3, 102, '/chapter-2', 2)`)
	mustExec(t, conn, `INSERT INTO reading_progress (id, media_id, chapter_id, progress, completed)
		VALUES (2000, 1, 1000, 0.75, 0)`)
	mustExec(t, conn, `INSERT INTO downloads (id, chapter_id, status) VALUES (3000, 1001, 'done')`)
	mustExec(t, conn, `INSERT INTO folders (id, name) VALUES (4000, 'Migration fixture')`)
	mustExec(t, conn, `INSERT INTO media_folders (media_id, folder_id) VALUES (1, 4000)`)

	before := repositoryIdentityFixtureCounts(t, conn)
	repoKeys := map[int64]string{}
	rows, err := conn.Query(`SELECT id, index_url FROM repositories ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id int64
		var indexURL string
		if err := rows.Scan(&id, &indexURL); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		key := repository.SideloadRepositoryKey
		if indexURL != "local:sideload" {
			key, err = repository.RepositoryIdentityKey(indexURL)
			if err != nil {
				rows.Close()
				t.Fatalf("derive repository key for %q: %v", indexURL, err)
			}
		}
		repoKeys[id] = key
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}

	legacyV1SyncKey := "org.example.shared\x1f/same-title"
	legacyV1AliasKey := "org.example.shared\x1f/merged-title"
	mustExec(t, conn, "UPDATE media SET sync_key = ? WHERE id = 1", legacyV1SyncKey)
	mustExec(t, conn, "INSERT INTO media_sync_aliases (key, media_id) VALUES (?, 1)", legacyV1AliasKey)

	script := syntheticRepositoryIdentityV2Script(repoKeys)
	if err := migrateRebuild(conn, "synthetic_repository_identity_v2.sql", script); err != nil {
		t.Fatalf("synthetic rebuild failed: %v", err)
	}

	after := repositoryIdentityFixtureCounts(t, conn)
	if before != after {
		t.Fatalf("row counts changed across rebuild: before=%v after=%v", before, after)
	}

	// Row counts alone do not prove that the rebuild preserved user-facing data.
	// Assert representative values and relationships from the dependent tables too.
	if got := scalar[string](t, conn, "SELECT title FROM media WHERE id = 1"); got != "Shared title" {
		t.Fatalf("media title changed across rebuild: %q", got)
	}
	if got := scalar[string](t, conn, "SELECT external_id FROM media WHERE id = 1"); got != "/same-title" {
		t.Fatalf("media external ID changed across rebuild: %q", got)
	}
	if got := scalar[int64](t, conn, "SELECT source_id FROM chapters WHERE id = 1000"); got != 100 {
		t.Fatalf("chapter source link changed across rebuild: %d", got)
	}
	if got := scalar[string](t, conn, "SELECT external_id FROM chapters WHERE id = 1000"); got != "/chapter-1" {
		t.Fatalf("chapter external ID changed across rebuild: %q", got)
	}
	if got := scalar[float64](t, conn, "SELECT progress FROM reading_progress WHERE id = 2000"); got != 0.75 {
		t.Fatalf("reading progress changed across rebuild: %v", got)
	}
	if got := scalar[bool](t, conn, "SELECT completed FROM reading_progress WHERE id = 2000"); got {
		t.Fatalf("reading completion state changed across rebuild: %v", got)
	}
	if got := scalar[int64](t, conn, "SELECT chapter_id FROM downloads WHERE id = 3000"); got != 1001 {
		t.Fatalf("download chapter link changed across rebuild: %d", got)
	}
	if got := scalar[string](t, conn, "SELECT status FROM downloads WHERE id = 3000"); got != "done" {
		t.Fatalf("download status changed across rebuild: %q", got)
	}
	if got := scalar[string](t, conn, "SELECT name FROM folders WHERE id = 4000"); got != "Migration fixture" {
		t.Fatalf("folder name changed across rebuild: %q", got)
	}
	if got := scalar[int64](t, conn, "SELECT folder_id FROM media_folders WHERE media_id = 1"); got != 4000 {
		t.Fatalf("media-folder relationship changed across rebuild: %d", got)
	}
	if got := scalar[string](t, conn, "SELECT base_url FROM extension_source_variants WHERE package_name = 'org.example.shared' AND source_id = 101"); got != "https://a.example" {
		t.Fatalf("source variant base URL changed across rebuild: %q", got)
	}

	for id, want := range repoKeys {
		got := scalar[string](t, conn, "SELECT repository_key FROM repositories WHERE id = ?", id)
		if got != want {
			t.Errorf("repository %d key = %q, want %q", id, got, want)
		}
	}
	var runtimeCount, distinctRuntimeCount int
	if err := conn.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT runtime_id) FROM extensions`).Scan(&runtimeCount, &distinctRuntimeCount); err != nil {
		t.Fatal(err)
	}
	if runtimeCount != 4 || distinctRuntimeCount != runtimeCount {
		t.Fatalf("runtime IDs are not unique: rows=%d distinct=%d", runtimeCount, distinctRuntimeCount)
	}
	if invalid := scalar[int](t, conn, `SELECT COUNT(*) FROM extensions WHERE length(runtime_id) != 36`); invalid != 0 {
		t.Fatalf("%d runtime IDs are not UUID-shaped", invalid)
	}

	if got := scalar[string](t, conn, "SELECT sync_key FROM media WHERE id = 1"); got != legacyV1SyncKey {
		t.Fatalf("legacy V1 sync_key changed during rebuild: %q", got)
	}
	if aliases := scalar[int](t, conn, "SELECT COUNT(*) FROM media_sync_aliases WHERE key = ? AND media_id = 1", legacyV1AliasKey); aliases != 1 {
		t.Fatalf("legacy V1 sync alias was not preserved: got %d rows", aliases)
	}

	wantA := repoKeys[1]
	wantB := repoKeys[2]

if got := scalar[string](t, conn, "SELECT repository_key FROM media_sources WHERE id = 100"); got != wantA {
		t.Errorf("retained source provenance = %q, want repository A key %q", got, wantA)
	}
	if got := scalar[string](t, conn, "SELECT repository_name FROM media_sources WHERE id = 100"); got != "Repository A" {
		t.Errorf("repository name snapshot = %q", got)
	}
	if got := scalar[sql.NullString](t, conn, "SELECT repository_key FROM media_sources WHERE id = 101"); got.Valid {
		t.Errorf("unknown historical source received guessed provenance %q", got.String)
	}
	if got := scalar[sql.NullString](t, conn, "SELECT repository_key FROM media_sources WHERE id = 102"); got.Valid {
		t.Errorf("moved remote extension was misclassified as sideload: %q", got.String)
	}
	if got := scalar[string](t, conn, "SELECT repository_key FROM media_sources WHERE id = 103"); got != repository.SideloadRepositoryKey {
		t.Errorf("explicit sideload source key = %q", got)
	}
	if got := scalar[sql.NullString](t, conn, "SELECT repository_key FROM extension_source_variants WHERE package_name = 'org.example.orphan'"); got.Valid {
		t.Errorf("orphaned variant received guessed provenance %q", got.String)
	}
	if got := scalar[sql.NullString](t, conn, "SELECT repository_key FROM extension_source_variants WHERE package_name = 'org.example.foreign'"); got.Valid {
		t.Errorf("variant with a mismatched extension package received provenance %q", got.String)
	}
	if got := scalar[sql.NullString](t, conn, "SELECT repository_key FROM media_sources WHERE id = 104"); got.Valid {
		t.Errorf("source with a mismatched extension package received provenance %q", got.String)
	}

	mustExec(t, conn, `INSERT INTO extensions
		(id, runtime_id, repository_id, package_name, name, version, content_type, lang, apk_url, source_id)
		VALUES (23, '00000000-0000-4000-8000-000000000023', 1,
		        'org.example.orphan', 'Recovered orphan', '1', 'manga', 'pt-BR',
		        'https://repo-a.example/orphan.apk', 303)`)
	if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = 101"); !got.Valid || got.Int64 != 23 {
		t.Fatalf("unique package did not relink its detached legacy source: %+v", got)
	}
	if got := scalar[string](t, conn, "SELECT repository_key FROM media_sources WHERE id = 101"); got != wantA {
		t.Fatalf("relinked legacy source repository key = %q, want %q", got, wantA)
	}

	if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = 102"); !got.Valid || got.Int64 != 12 {
		t.Fatalf("moved source fixture was not attached before variant removal: %+v", got)
	}
	mustExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title)
		VALUES (22, 'Foreign snapshot for moved variant', '/moved-foreign', 'manga', 'Foreign snapshot')`)
	mustExec(t, conn, `INSERT INTO media_sources
		(id, media_id, kind, extension_id, extension_name, package_name, external_id, title, priority, legacy_source_id, repository_key, repository_name)
		VALUES (9004, 22, 'extension', 12, 'Moved from remote', 'org.example.moved', '/moved-foreign',
		        'Foreign snapshot', 0, 404, ?, 'Repository B')`, wantB)
	mustExec(t, conn, "DELETE FROM extension_source_variants WHERE repository_key IS NULL AND package_name = 'org.example.moved' AND source_id = 404")
	if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = 9004"); !got.Valid || got.Int64 != 12 {
		t.Fatalf("removing a NULL-provenance variant detached a source with known foreign repository key: %+v", got)
	}
	if got := scalar[string](t, conn, "SELECT repository_key FROM media_sources WHERE id = 9004"); got != wantB {
		t.Fatalf("removing a NULL-provenance variant changed foreign source repository key: %q", got)
	}
	if removedAt := scalar[sql.NullTime](t, conn, "SELECT extension_removed_at FROM media_sources WHERE id = 9004"); removedAt.Valid {
		t.Fatalf("foreign source received extension_removed_at after unrelated variant removal: %v", removedAt.Time)
	}
	if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = 102"); got.Valid {
		t.Fatalf("removing a NULL-provenance variant left the old extension attached: %+v", got)
	}
	if removedAt := scalar[sql.NullTime](t, conn, "SELECT extension_removed_at FROM media_sources WHERE id = 102"); !removedAt.Valid {
		t.Fatal("removing a NULL-provenance variant did not stamp extension_removed_at")
	}

	// A variant must not relink a source to extension B while claiming
	// repository A's identity. Exercise both INSERT and UPDATE triggers.
	mustExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title)
		VALUES
			(23, 'Cross-repo variant insert', '/cross-repo-insert', 'manga', 'Cross-repo insert'),
			(24, 'Cross-repo variant update', '/cross-repo-update', 'manga', 'Cross-repo update')`)
	mustExec(t, conn, `INSERT INTO media_sources
		(id, media_id, kind, extension_name, package_name, external_id, title, priority, legacy_source_id, repository_key, repository_name, extension_removed_at)
		VALUES
			(9005, 23, 'extension', 'Cross-repo variant insert', 'org.example.independent', '/cross-repo-insert', 'Cross-repo insert', 0, 888, ?, 'Repository A', CURRENT_TIMESTAMP),
			(9006, 24, 'extension', 'Cross-repo variant update', 'org.example.independent', '/cross-repo-update', 'Cross-repo update', 0, 889, ?, 'Repository A', CURRENT_TIMESTAMP)`, wantA, wantA)
	mustExec(t, conn, `INSERT INTO extension_source_variants
		(repository_key, package_name, source_id, extension_id, name, lang, content_type, available)
		VALUES (?, 'org.example.independent', 888, 11, 'Wrong repository owner', 'en', 'manga', TRUE)`, wantA)
	mustExec(t, conn, `INSERT INTO extension_source_variants
		(repository_key, package_name, source_id, extension_id, name, lang, content_type, available)
		VALUES (?, 'org.example.independent', 889, NULL, 'Pending wrong repository owner', 'en', 'manga', TRUE)`, wantA)
	mustExec(t, conn, `UPDATE extension_source_variants
		SET extension_id = 11
		WHERE repository_key = ? AND package_name = 'org.example.independent' AND source_id = 889`, wantA)
	for _, sourceID := range []int64{9005, 9006} {
		if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = ?", sourceID); got.Valid {
			t.Fatalf("cross-repository variant trigger relinked media source %d to extension %d", sourceID, got.Int64)
		}
		if got := scalar[string](t, conn, "SELECT repository_key FROM media_sources WHERE id = ?", sourceID); got != wantA {
			t.Fatalf("cross-repository variant trigger changed source %d repository key to %q", sourceID, got)
		}
		if removedAt := scalar[sql.NullTime](t, conn, "SELECT extension_removed_at FROM media_sources WHERE id = ?", sourceID); !removedAt.Valid {
			t.Fatalf("cross-repository variant trigger cleared the removal marker for source %d", sourceID)
		}
	}

	if trigger := scalar[int](t, conn, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name = 'title_sources_relink'"); trigger != 0 {
		t.Fatalf("legacy package-only relink trigger survived the rebuild: %d", trigger)
	}
	if _, err := conn.Exec(`INSERT INTO extension_source_variants
		(repository_key, package_name, source_id, extension_id, name, lang, content_type, available)
		VALUES (NULL, 'org.example.orphan', 303, NULL, 'Duplicate orphan', 'pt-BR', 'manga', FALSE)`); err == nil {
		t.Fatal("unknown-provenance source variant accepted a duplicate package/source identity")
	}

	// Repository-aware triggers must keep identical package/source pairs isolated.
	mustExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title)
		VALUES (18, 'Independent B update source', '/variant-update', 'manga', 'Variant update source')`)
	mustExec(t, conn, `INSERT INTO media_sources
		(id, media_id, kind, extension_name, package_name, external_id, title, priority, legacy_source_id, repository_key, repository_name)
		VALUES (117, 18, 'extension', 'Independent B', 'org.example.independent', '/variant-update',
		        'Variant update source', 0, 202, ?, 'Repository B')`, wantB)
	mustExec(t, conn, "UPDATE extension_source_variants SET available = FALSE WHERE repository_key = ? AND package_name = 'org.example.independent' AND source_id = 202", wantB)
	mustExec(t, conn, "UPDATE extension_source_variants SET available = TRUE WHERE repository_key = ? AND package_name = 'org.example.independent' AND source_id = 202", wantB)
	if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = 117"); !got.Valid || got.Int64 != 11 {
		t.Fatalf("available variant update did not relink the exact repository source: %+v", got)
	}

	mustExec(t, conn, `INSERT INTO extensions
		(id, runtime_id, repository_id, package_name, name, version, content_type, lang, apk_url, source_id)
		VALUES (20, '00000000-0000-4000-8000-000000000020', 2,
		        'org.example.shared', 'Shared B', '1', 'manga', 'pt-BR', 'https://repo-b.example/shared.apk', 101)`)
	if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = 115"); got.Valid {
		t.Fatalf("legacy package-only relink attached an unprovenanced source to repository B: %+v", got)
	}
	if got := scalar[sql.NullString](t, conn, "SELECT repository_key FROM media_sources WHERE id = 115"); got.Valid {
		t.Fatalf("ambiguous source received guessed repository provenance: %q", got.String)
	}
	mustExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title)
		VALUES (5, 'Shared B', '/same-title', 'manga', 'Shared title B')`)
	mustExec(t, conn, `INSERT INTO media_sources
		(id, media_id, kind, extension_id, extension_name, package_name, external_id, title, priority, legacy_source_id, repository_key, repository_name)
		VALUES (105, 5, 'extension', 20, 'Shared B', 'org.example.shared', '/same-title', 'Shared title B', 0, 101, ?, 'Repository B')`, wantB)

	if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = 115"); got.Valid {
		t.Fatalf("ambiguous detached source was linked to repository B: %+v", got)
	}
	mustExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title) VALUES (15, 'Duplicate orphan identity', '/orphan-entry', 'manga', 'Duplicate orphan identity')`)
	if _, err := conn.Exec(`INSERT INTO media_sources (media_id, kind, extension_name, package_name, external_id, title, priority, legacy_source_id, repository_key, repository_name) VALUES (15, 'extension', 'Duplicate orphan identity', 'org.example.shared', '/orphan-entry', 'Duplicate', 0, 303, NULL, NULL)`); err == nil {
		t.Fatal("unknown-provenance media source accepted a duplicate package/source/external identity")
	}

	// NULL legacy_source_id is an unknown source ID, not a wildcard or a match on packageName alone.
	mustExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title) VALUES
		(9, 'Unknown Source ID A', '/unknown-source-id', 'manga', 'Unknown Source ID A'),
		(10, 'Unknown Source ID B', '/unknown-source-id', 'manga', 'Unknown Source ID B'),
		(11, 'Duplicate Unknown Source ID A', '/unknown-source-id', 'manga', 'Duplicate Unknown Source ID A'),
		(12, 'Known Other Source ID A', '/unknown-source-id', 'manga', 'Known Other Source ID A')`)
	mustExec(t, conn, `INSERT INTO media_sources
		(id, media_id, kind, extension_name, package_name, external_id, title, priority, legacy_source_id, repository_key, repository_name)
		VALUES
		(107, 9, 'extension', 'Shared A', 'org.example.shared', '/unknown-source-id', 'Unknown Source ID A', 0, NULL, ?, 'Repository A'),
		(108, 10, 'extension', 'Shared B', 'org.example.shared', '/unknown-source-id', 'Unknown Source ID B', 0, NULL, ?, 'Repository B'),
		(110, 12, 'extension', 'Shared A', 'org.example.shared', '/unknown-source-id', 'Known Other Source ID A', 0, 777, ?, 'Repository A')`,
		wantA, wantB, wantA)
	if _, err := conn.Exec(`INSERT INTO media_sources
		(media_id, kind, extension_name, package_name, external_id, title, priority, legacy_source_id, repository_key, repository_name)
		VALUES (11, 'extension', 'Duplicate Shared A', 'org.example.shared', '/unknown-source-id', 'Duplicate', 0, NULL, ?, 'Repository A')`, wantA); err == nil {
		t.Fatal("same repository accepted duplicate source identity when legacy_source_id is NULL")
	}
	mustExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title) VALUES (16, 'Unknown repository source', '/unknown-repo-source', 'manga', 'Unknown repository source')`)
	mustExec(t, conn, `INSERT INTO media_sources (media_id, kind, extension_name, package_name, external_id, title, priority, legacy_source_id) VALUES (16, 'extension', 'Unknown repository source', 'org.example.unknown', '/unknown-repo-source', 'Unknown', 0, NULL)`)
	mustExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title) VALUES (17, 'Duplicate unknown repository source', '/unknown-repo-source', 'manga', 'Duplicate unknown repository source')`)
	if _, err := conn.Exec(`INSERT INTO media_sources (media_id, kind, extension_name, package_name, external_id, title, priority, legacy_source_id) VALUES (17, 'extension', 'Duplicate unknown repository source', 'org.example.unknown', '/unknown-repo-source', 'Duplicate', 0, NULL)`); err == nil {
		t.Fatal("unknown repository key lost uniqueness for NULL legacy_source_id")
	}

	// Updating a variant must only relink the exact numeric source ID; NULL stays unknown.
	mustExec(t, conn, `UPDATE extension_source_variants SET available = FALSE
		WHERE repository_key = ? AND package_name = 'org.example.shared' AND source_id = 101`, wantA)
	mustExec(t, conn, `UPDATE extension_source_variants SET available = TRUE
		WHERE repository_key = ? AND package_name = 'org.example.shared' AND source_id = 101`, wantA)
	for _, sourceID := range []int64{107, 108, 110} {
		if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = ?", sourceID); got.Valid {
			t.Fatalf("source with unknown/different legacy_source_id was guessed onto extension: source=%d owner=%+v", sourceID, got)
		}
	}

	// Legacy title/source and source-variant lookups are allowed only while packageName
	// remains unique. Variant-ID callers can still address each repository's row directly.
	queries := sqlcgen.New(conn)
	if _, err := queries.GetExtensionSourceVariant(context.Background(), "org.example.shared", 101); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("legacy source variant lookup ambiguity error = %v, want sql.ErrNoRows", err)
	}
	for _, extensionID := range []int64{10, 20} {
		variant, err := queries.GetExtensionSourceVariantByExtensionID(context.Background(), extensionID, 101)
		if err != nil {
			t.Fatalf("extension-ID source variant lookup for %d: %v", extensionID, err)
		}
		if !variant.ExtensionID.Valid || variant.ExtensionID.Int64 != extensionID {
			t.Fatalf("extension-ID source variant lookup returned %+v, want extension %d", variant, extensionID)
		}
	}
	if _, err := queries.GetExtensionSourceVariantByExtensionID(context.Background(), 10, 999); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("mismatched package variant lookup error = %v, want sql.ErrNoRows", err)
	}
	ownerVariants, err := queries.ListExtensionSourceVariants(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(ownerVariants) != 1 || ownerVariants[0].PackageName != "org.example.shared" {
		t.Fatalf("extension 10 listed mismatched variant metadata: %+v", ownerVariants)
	}
	if err := queries.MarkExtensionSourceVariantsUnavailableByExtensionID(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	if available := scalar[int](t, conn, "SELECT available FROM extension_source_variants WHERE package_name = 'org.example.foreign' AND source_id = 999"); available != 1 {
		t.Fatal("refresh for extension 10 changed the mismatched package's variant")
	}
	mustExec(t, conn, "UPDATE extension_source_variants SET available = TRUE WHERE repository_key = ? AND package_name = 'org.example.shared' AND source_id = 101", wantA)
	if err := queries.MarkExtensionSourceVariantsUnavailable(context.Background(), "org.example.shared"); err != nil {
		t.Fatal(err)
	}
	if err := queries.DeleteExtensionSourceVariants(context.Background(), "org.example.shared"); err != nil {
		t.Fatal(err)
	}
	if count := scalar[int](t, conn, "SELECT COUNT(*) FROM extension_source_variants WHERE package_name = 'org.example.shared' AND available = TRUE"); count != 2 {
		t.Fatalf("ambiguous legacy package mutation changed %d variants; want both repository variants still available", count)
	}
	if _, err := queries.GetMediaBySource(context.Background(), sqlcgen.GetMediaBySourceParams{
		PackageName: "org.example.shared", ExternalID: "/same-title", LegacySourceID: 101,
	}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("legacy GetMediaBySource ambiguity error = %v, want sql.ErrNoRows", err)
	}

	mustExec(t, conn, `DELETE FROM extensions WHERE id = 10`)
	mustExec(t, conn, `INSERT INTO extensions
		(id, runtime_id, repository_id, package_name, name, version, content_type, lang, apk_url, source_id)
		VALUES (21, '00000000-0000-4000-8000-000000000021', 1,
		        'org.example.shared', 'Shared A Reinstalled', '2', 'manga', 'en', 'https://repo-a.example/shared-v2.apk', 101)`)
	if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = 100"); !got.Valid || got.Int64 != 21 {
		t.Fatalf("reinstall in repository A did not relink its source: %+v", got)
	}
	for _, sourceID := range []int64{107, 108, 110} {
		if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = ?", sourceID); got.Valid {
			t.Fatalf("reinstall guessed owner for unknown/foreign source identity %d: %+v", sourceID, got)
		}
	}
	if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = 105"); !got.Valid || got.Int64 != 20 {
		t.Fatalf("repository A reinstall changed repository B source: %+v", got)
	}
	mustExec(t, conn, "DELETE FROM extension_source_variants WHERE repository_key = ? AND package_name = 'org.example.shared' AND source_id = 101", wantA)
	if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = 100"); got.Valid {
		t.Fatalf("removing repository A variant left it attached: %+v", got)
	}
	if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = 105"); !got.Valid || got.Int64 != 20 {
		t.Fatalf("removing repository A variant detached repository B source: %+v", got)
	}
	mustExec(t, conn, `INSERT INTO extension_source_variants
		(repository_key, package_name, source_id, extension_id, name, lang, content_type, available)
		VALUES (?, 'org.example.shared', 101, 21, 'Shared A Reinstalled', 'en', 'manga', TRUE)`, wantA)
	if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = 100"); !got.Valid || got.Int64 != 21 {
		t.Fatalf("reinserting repository A variant did not restore its source: %+v", got)
	}

	// A remote extension moved to the Sideloaded repository retains its APK URL
	// as historical provenance. Changing its source ID must not reclassify it as
	// an explicitly sideloaded artifact; an explicit local file has an empty APK URL.
	mustExec(t, conn, "UPDATE extensions SET source_id = 606 WHERE id = 12")
	if variants := scalar[int](t, conn, "SELECT COUNT(*) FROM extension_source_variants WHERE repository_key = ? AND package_name = 'org.example.moved' AND source_id = 606", repository.SideloadRepositoryKey); variants != 0 {
		t.Fatalf("remote extension moved to Sideloaded was misclassified as explicit sideload: %d variants", variants)
	}
	mustExec(t, conn, "UPDATE extensions SET source_id = 505 WHERE id = 13")
	if got := scalar[string](t, conn, "SELECT repository_key FROM extension_source_variants WHERE package_name = 'org.example.local' AND source_id = 505"); got != repository.SideloadRepositoryKey {
		t.Fatalf("explicit sideload variant repository key = %q, want %q", got, repository.SideloadRepositoryKey)
	}
	if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = 103"); !got.Valid || got.Int64 != 13 {
		t.Fatalf("explicit sideload source was not relinked: %+v", got)
	}

	// Updating the default Source ID changes preference only inside its owning repository.
	mustExec(t, conn, "UPDATE extensions SET source_id = 202 WHERE id = 21")
	if scalar[bool](t, conn, "SELECT is_preferred FROM extension_source_variants WHERE repository_key = ? AND package_name = 'org.example.shared' AND source_id = 101", wantA) {
		t.Fatal("previous default variant in repository A stayed preferred")
	}
	if !scalar[bool](t, conn, "SELECT is_preferred FROM extension_source_variants WHERE repository_key = ? AND package_name = 'org.example.shared' AND source_id = 202", wantA) {
		t.Fatal("new default variant in repository A was not preferred")
	}
	if !scalar[bool](t, conn, "SELECT is_preferred FROM extension_source_variants WHERE repository_key = ? AND package_name = 'org.example.shared' AND source_id = 101", wantB) {
		t.Fatal("changing repository A preference changed repository B")
	}

	// The composite identity permits the same package and Source ID in another repo,
	// while still rejecting duplicates inside one repo.
	if _, err := conn.Exec(`INSERT INTO extensions
		(id, runtime_id, repository_id, package_name, name, version, content_type, lang, apk_url)
		VALUES (22, '00000000-0000-4000-8000-000000000022', 2,
		        'org.example.shared', 'Duplicate B', '1', 'manga', 'en', 'https://repo-b.example/duplicate.apk')`); err == nil {
		t.Fatal("same repository accepted a duplicate package_name")
	}
	if _, err := conn.Exec(`INSERT INTO extension_source_variants
		(repository_key, package_name, source_id, name)
		VALUES (?, 'org.example.shared', 101, 'Duplicate A')`, wantA); err == nil {
		t.Fatal("same repository accepted a duplicate variant identity")
	}

	// A retained numeric extension_id is not enough when its package_name
	// disagrees with the source's retained package provenance.
	mismatchedProjection, err := queries.ListSourcesOfTitles(context.Background(), []int64{7})
	if err != nil || len(mismatchedProjection) != 1 {
		t.Fatalf("mismatched source projection returned %d rows, err=%v; want exactly one row", len(mismatchedProjection), err)
	}
	if mismatchedProjection[0].Available || mismatchedProjection[0].ExtensionIconURL.Valid || mismatchedProjection[0].ExtensionLang.Valid {
		t.Fatalf("mismatched package reused the pointed extension's variant metadata: %+v", mismatchedProjection[0])
	}

	// A detached legacy media source has no repository_key and no extension_id.
	// If its packageName now exists in two repositories, the display fallback must
	// neither duplicate the title row nor borrow either repository's variant metadata.
	mustExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title)
		VALUES (8, 'Unavailable shared source', '/orphan-entry', 'manga', 'Unassigned source')`)
	mustExec(t, conn, `INSERT INTO media_sources
		(id, media_id, kind, extension_name, package_name, external_id, title, priority, legacy_source_id, repository_key, repository_name, extension_removed_at)
		VALUES (106, 8, 'extension', 'Unavailable shared source', 'org.example.shared', '/orphan-entry', 'Unassigned source', 0, 101, NULL, NULL, CURRENT_TIMESTAMP)`)
	ambiguousSources, err := queries.ListSourcesOfTitles(context.Background(), []int64{8})
	if err != nil || len(ambiguousSources) != 1 {
		t.Fatalf("ambiguous unassigned source projection returned %d rows, err=%v; want exactly one row", len(ambiguousSources), err)
	}
	if ambiguousSources[0].Available || ambiguousSources[0].ExtensionIconURL.Valid || ambiguousSources[0].ExtensionLang.Valid {
		t.Fatalf("ambiguous unassigned source borrowed repository metadata: %+v", ambiguousSources[0])
	}

	// The media-source identity must likewise be repository-scoped.
	mustExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title)
		VALUES (6, 'Shared A duplicate', '/same-title', 'manga', 'Duplicate source title')`)
	if _, err := conn.Exec(`INSERT INTO media_sources
		(media_id, kind, extension_id, extension_name, package_name, external_id, title, priority, legacy_source_id, repository_key, repository_name)
		VALUES (6, 'extension', 21, 'Shared A', 'org.example.shared', '/same-title', 'Duplicate source title', 0, 101, ?, 'Repository A')`, wantA); err == nil {
		t.Fatal("same repository accepted a duplicate source identity")
	}
	// Archiving is not deletion or a move to the sideload namespace. Installed
	// artifacts, repository ownership, source links, and variants must remain intact.
	mustExec(t, conn, "UPDATE extensions SET installed = TRUE, jar_path = '/synthetic/cache/shared-a.apk' WHERE id = 21")
	mustExec(t, conn, "UPDATE repositories SET archived_at = CURRENT_TIMESTAMP WHERE id = 1")
	if got := scalar[string](t, conn, "SELECT repository_key FROM repositories WHERE id = 1"); got != wantA {
		t.Errorf("archiving a repository changed its stable identity: %q", got)
	}
	if got := scalar[int64](t, conn, "SELECT repository_id FROM extensions WHERE id = 21"); got != 1 {
		t.Errorf("archiving moved the installed extension to repository %d, want original repository 1", got)
	}
	if !scalar[bool](t, conn, "SELECT installed FROM extensions WHERE id = 21") {
		t.Fatal("archiving made the installed extension unavailable")
	}
	if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = 100"); !got.Valid || got.Int64 != 21 {
		t.Fatalf("archiving detached the source provenance: %+v", got)
	}
	if variants := scalar[int](t, conn, "SELECT COUNT(*) FROM extension_source_variants WHERE repository_key = ? AND package_name = 'org.example.shared' AND source_id = 202", wantA); variants != 1 {
		t.Fatalf("archiving removed retained source variants: got %d, want 1", variants)
	}
	if repositories := scalar[int](t, conn, "SELECT COUNT(*) FROM repositories WHERE id = 1 AND archived_at IS NOT NULL"); repositories != 1 {
		t.Fatalf("archiving physically removed the repository row: got %d", repositories)
	}

	// Isolate Mihon-specific relink triggers from variant relink triggers.
	mustExec(t, conn, "DROP TRIGGER extension_source_default_insert_v2")
	mustExec(t, conn, "DROP TRIGGER extension_source_variant_relink_insert_v2")
	mustExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title)
		VALUES (19, 'Mihon insert source', '/mihon-insert', 'manga', 'Mihon insert source')`)
	mustExec(t, conn, `INSERT INTO media_sources
		(id, media_id, kind, extension_name, package_name, external_id, title, priority, legacy_source_id, repository_key, repository_name)
		VALUES (9001, 19, 'extension', 'Mihon insert source', 'org.example.mihon.insert', '/mihon-insert',
		        'Mihon insert source', 0, 701, ?, 'Repository A')`, wantA)
	mustExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title)
		VALUES (20, 'Mihon unknown insert source', '/mihon-insert-unknown', 'manga', 'Mihon unknown insert source')`)
	mustExec(t, conn, `INSERT INTO media_sources
		(id, media_id, kind, extension_name, package_name, external_id, title, priority, legacy_source_id)
		VALUES (9002, 20, 'extension', 'Mihon unknown insert source', 'org.example.mihon.insert', '/mihon-insert-unknown',
		        'Mihon unknown insert source', 0, 701)`)
	mustExec(t, conn, `INSERT INTO extensions
		(id, runtime_id, repository_id, package_name, name, version, content_type, lang, apk_url, source_id)
		VALUES (24, '00000000-0000-4000-8000-000000000024', 1,
		        'org.example.mihon.insert', 'Mihon Insert', '1', 'manga', 'en',
		        'https://repo-a.example/mihon.apk', 701)`)
	if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = 9001"); !got.Valid || got.Int64 != 24 {
		t.Fatalf("Mihon insert trigger did not relink exact repository provenance: %+v", got)
	}
	if got := scalar[sql.NullString](t, conn, "SELECT repository_key FROM media_sources WHERE id = 9002"); !got.Valid || got.String != wantA {
		t.Fatalf("Mihon insert trigger did not promote unique NULL provenance: %+v", got)
	}
	if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = 9002"); !got.Valid || got.Int64 != 24 {
		t.Fatalf("Mihon insert trigger failed to relink unique NULL provenance: %+v", got)
	}

	mustExec(t, conn, "DROP TRIGGER extension_source_default_update_v2")
	mustExec(t, conn, "DROP TRIGGER extension_source_variant_relink_update_v2")
	mustExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title)
		VALUES (21, 'Shared B Mihon update', '/mihon-update', 'manga', 'Shared B Mihon update')`)
	mustExec(t, conn, `INSERT INTO media_sources
		(id, media_id, kind, extension_name, package_name, external_id, title, priority, legacy_source_id, repository_key, repository_name)
		VALUES (9003, 21, 'extension', 'Shared B Mihon update', 'org.example.shared', '/mihon-update',
		        'Shared B Mihon update', 0, 111, ?, 'Repository B')`, wantB)
	mustExec(t, conn, "UPDATE extensions SET source_id = 111 WHERE id = 20")
	if got := scalar[sql.NullInt64](t, conn, "SELECT extension_id FROM media_sources WHERE id = 9003"); !got.Valid || got.Int64 != 20 {
		t.Fatalf("Mihon source_id trigger failed to relink exact repository B with duplicate package: %+v", got)
	}
	if got := scalar[string](t, conn, "SELECT repository_key FROM media_sources WHERE id = 9003"); got != wantB {
		t.Fatalf("Mihon source_id trigger changed repository B provenance: %q", got)
	}

	fkViolations := scalar[int](t, conn, "SELECT COUNT(*) FROM pragma_foreign_key_check")
	if fkViolations != 0 {
		t.Fatalf("synthetic rebuild left %d foreign-key violations", fkViolations)
	}
}


func syntheticRepositoryIdentityV2Script(repoKeys map[int64]string) string {
	var script []string
	script = append(script,
		"ALTER TABLE repositories ADD COLUMN repository_key TEXT;",
		"ALTER TABLE repositories ADD COLUMN archived_at TIMESTAMP;",
	)
	for id, key := range repoKeys {
		script = append(script, fmt.Sprintf("UPDATE repositories SET repository_key = %s WHERE id = %d;", sqlString(key), id))
	}
	script = append(script,
		"CREATE UNIQUE INDEX idx_repositories_repository_key ON repositories(repository_key);",
		"DROP TRIGGER IF EXISTS extension_source_variant_relink;",
		"DROP TRIGGER IF EXISTS extension_source_variant_removed;",
		"DROP TRIGGER IF EXISTS extension_source_default_insert;",
		"DROP TRIGGER IF EXISTS extension_source_default_update;",
		"DROP TRIGGER IF EXISTS extension_source_variant_relink_update;",
		"DROP TRIGGER IF EXISTS mihon_source_relink_insert;",
		"DROP TRIGGER IF EXISTS mihon_source_relink_source_id;",
		"DROP TRIGGER IF EXISTS title_sources_relink;",
		`CREATE TABLE extensions_new (
			id INTEGER PRIMARY KEY,
			runtime_id TEXT NOT NULL UNIQUE,
			repository_id INTEGER NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
			package_name TEXT NOT NULL,
			name TEXT NOT NULL,
			version TEXT NOT NULL,
			content_type TEXT NOT NULL CHECK (content_type IN ('manga', 'novel', 'anime')),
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
			needs_update BOOLEAN GENERATED ALWAYS AS (
				installed AND installed_version IS NOT NULL AND installed_version != version
			) STORED,
			is_nsfw BOOLEAN NOT NULL DEFAULT FALSE,
			supports_latest BOOLEAN NOT NULL DEFAULT TRUE,
			source_id INTEGER NOT NULL DEFAULT 0,
			base_url TEXT NOT NULL DEFAULT '',
			UNIQUE(repository_id, package_name)
		);`,
		`INSERT INTO extensions_new (
			id, runtime_id, repository_id, package_name, name, version, content_type, lang,
			icon_url, icon_local_path, apk_url, jar_url, jar_path, installed, enabled,
			discovered_at, installed_at, installed_version, is_nsfw, supports_latest, source_id, base_url
		)
		SELECT id,
			lower(hex(randomblob(4))) || '-' || lower(hex(randomblob(2))) || '-4' ||
			substr(lower(hex(randomblob(2))), 2) || '-' ||
			substr('89ab', abs(random()) % 4 + 1, 1) || substr(lower(hex(randomblob(2))), 2) || '-' ||
			lower(hex(randomblob(6))),
			repository_id, package_name, name, version, content_type, lang,
			icon_url, icon_local_path, apk_url, jar_url, jar_path, installed, enabled,
			discovered_at, installed_at, installed_version, is_nsfw, supports_latest, source_id, base_url
		FROM extensions;`,
		"DROP TABLE extensions;",
		"ALTER TABLE extensions_new RENAME TO extensions;",
		"CREATE INDEX idx_extensions_repository_id ON extensions(repository_id);",
		"CREATE INDEX idx_extensions_installed ON extensions(installed) WHERE installed = TRUE;",
		`CREATE TABLE extension_source_variants_new (
			repository_key TEXT,
			package_name TEXT NOT NULL,
			source_id INTEGER NOT NULL,
			extension_id INTEGER REFERENCES extensions(id) ON DELETE SET NULL,
			name TEXT NOT NULL DEFAULT '',
			lang TEXT NOT NULL DEFAULT 'all',
			icon_url TEXT,
			content_type TEXT NOT NULL DEFAULT 'manga',
			supports_latest BOOLEAN NOT NULL DEFAULT TRUE,
			base_url TEXT NOT NULL DEFAULT '',
			is_preferred BOOLEAN NOT NULL DEFAULT FALSE,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			available BOOLEAN NOT NULL DEFAULT TRUE CHECK (available IN (TRUE, FALSE)),
			PRIMARY KEY(repository_key, package_name, source_id)
		);`,
		`INSERT INTO extension_source_variants_new (
			rowid, repository_key, package_name, source_id, extension_id, name, lang, icon_url,
			content_type, supports_latest, base_url, is_preferred, updated_at, available
		)
		SELECT v.rowid,
			CASE WHEN r.index_url = 'local:sideload' AND e.apk_url != '' THEN NULL ELSE r.repository_key END,
			v.package_name, v.source_id, v.extension_id, v.name, v.lang, v.icon_url,
			v.content_type, v.supports_latest, v.base_url, v.is_preferred, v.updated_at, v.available
		FROM extension_source_variants v
		LEFT JOIN extensions e ON e.id = v.extension_id AND e.package_name = v.package_name
		LEFT JOIN repositories r ON r.id = e.repository_id;`,
		"DROP TABLE extension_source_variants;",
		"ALTER TABLE extension_source_variants_new RENAME TO extension_source_variants;",
		"CREATE INDEX idx_extension_source_variants_extension ON extension_source_variants(extension_id);",
		"CREATE INDEX idx_extension_source_variants_source_id ON extension_source_variants(source_id);",
		`CREATE UNIQUE INDEX idx_extension_source_variants_unknown_identity
			ON extension_source_variants(package_name, source_id)
			WHERE repository_key IS NULL;`,
		"ALTER TABLE media_sources ADD COLUMN repository_key TEXT;",
		"ALTER TABLE media_sources ADD COLUMN repository_name TEXT;",
		`UPDATE media_sources
		SET repository_key = (
			SELECT CASE WHEN r.index_url = 'local:sideload' AND e.apk_url != '' THEN NULL ELSE r.repository_key END
			FROM extensions e JOIN repositories r ON r.id = e.repository_id
			WHERE e.id = media_sources.extension_id
			  AND media_sources.kind = 'extension'
			  AND media_sources.package_name != ''
			  AND media_sources.package_name = e.package_name
		),
		repository_name = (
			SELECT CASE
				WHEN r.index_url = 'local:sideload' AND e.apk_url != '' THEN NULL
				WHEN r.index_url = 'local:sideload' THEN 'Sideloaded'
				ELSE COALESCE(NULLIF(r.name, ''), r.index_url)
			END
			FROM extensions e JOIN repositories r ON r.id = e.repository_id
			WHERE e.id = media_sources.extension_id
			  AND media_sources.kind = 'extension'
			  AND media_sources.package_name != ''
			  AND media_sources.package_name = e.package_name
		)
		WHERE extension_id IS NOT NULL;`,
		"DROP INDEX IF EXISTS idx_media_sources_identity;",
		`CREATE UNIQUE INDEX idx_media_sources_repository_identity
			ON media_sources(repository_key, package_name, COALESCE(legacy_source_id, 0), external_id)
			WHERE kind = 'extension' AND repository_key IS NOT NULL AND package_name != '';`,
		`CREATE UNIQUE INDEX idx_media_sources_unknown_identity
			ON media_sources(package_name, COALESCE(legacy_source_id, 0), external_id)
			WHERE kind = 'extension' AND repository_key IS NULL AND package_name != '';`,
		`CREATE TRIGGER extension_source_variant_relink_insert_v2
		AFTER INSERT ON extension_source_variants
		WHEN NEW.extension_id IS NOT NULL AND NEW.available = TRUE AND NEW.package_name != ''
		 AND EXISTS (
			SELECT 1 FROM extensions owner_extension
			WHERE owner_extension.id = NEW.extension_id
			  AND owner_extension.package_name = NEW.package_name
			  AND (
				  NEW.repository_key IS NULL
				  OR owner_extension.repository_id = (
					  SELECT id FROM repositories WHERE repository_key = NEW.repository_key
				  )
			  )
		 )
		BEGIN
			UPDATE media_sources
			SET extension_id = NEW.extension_id,
				extension_name = NEW.name,
				extension_removed_at = NULL
			WHERE kind = 'extension'
			  AND (
			  repository_key = NEW.repository_key
			  OR (
				  repository_key IS NULL
				  AND (
					  extension_id = NEW.extension_id
					  OR (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = NEW.package_name) = 1
				  )
			  )
		  )
			  AND package_name = NEW.package_name
			  AND legacy_source_id = NEW.source_id
			  AND (extension_id IS NULL OR extension_id = NEW.extension_id);
		END;`,
		`CREATE TRIGGER extension_source_variant_relink_update_v2
		AFTER UPDATE OF extension_id, available ON extension_source_variants
		WHEN NEW.extension_id IS NOT NULL AND NEW.available = TRUE AND NEW.package_name != ''
		 AND EXISTS (
			SELECT 1 FROM extensions owner_extension
			WHERE owner_extension.id = NEW.extension_id
			  AND owner_extension.package_name = NEW.package_name
			  AND (
				  NEW.repository_key IS NULL
				  OR owner_extension.repository_id = (
					  SELECT id FROM repositories WHERE repository_key = NEW.repository_key
				  )
			  )
		 )
		BEGIN
			UPDATE media_sources
			SET extension_id = NEW.extension_id,
				extension_name = NEW.name,
				extension_removed_at = NULL
			WHERE kind = 'extension'
			  AND (
			  repository_key = NEW.repository_key
			  OR (
				  repository_key IS NULL
				  AND (
					  extension_id = NEW.extension_id
					  OR (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = NEW.package_name) = 1
				  )
			  )
		  )
			  AND package_name = NEW.package_name
			  AND legacy_source_id = NEW.source_id
			  AND (extension_id IS NULL OR extension_id = NEW.extension_id);
		END;`,
		`CREATE TRIGGER extension_source_variant_removed_v2
		AFTER DELETE ON extension_source_variants
		WHEN OLD.extension_id IS NOT NULL
		BEGIN
			UPDATE media_sources
			SET extension_id = NULL,
				extension_removed_at = CURRENT_TIMESTAMP
			WHERE kind = 'extension'
			  AND repository_key IS OLD.repository_key
			  AND package_name = OLD.package_name
			  AND legacy_source_id = OLD.source_id
			  AND extension_id = OLD.extension_id;
		END;`,
		`CREATE TRIGGER extension_source_default_insert_v2
		AFTER INSERT ON extensions
		WHEN NEW.source_id != 0 AND NEW.package_name != ''
		  AND NOT EXISTS (
			SELECT 1 FROM repositories r
			WHERE r.id = NEW.repository_id
			  AND r.index_url = 'local:sideload'
			  AND NEW.apk_url != ''
		  )
		BEGIN
			INSERT INTO extension_source_variants
				(repository_key, package_name, source_id, extension_id, name, lang, icon_url,
				 content_type, supports_latest, base_url, is_preferred, available)
			SELECT r.repository_key, NEW.package_name, NEW.source_id, NEW.id, NEW.name, NEW.lang,
				NEW.icon_url, NEW.content_type, NEW.supports_latest, NEW.base_url, TRUE, TRUE
			FROM repositories r
			WHERE r.id = NEW.repository_id AND r.repository_key IS NOT NULL
			ON CONFLICT(repository_key, package_name, source_id) DO UPDATE SET
				extension_id = excluded.extension_id,
				name = excluded.name,
				lang = excluded.lang,
				icon_url = excluded.icon_url,
				content_type = excluded.content_type,
				supports_latest = excluded.supports_latest,
				base_url = excluded.base_url,
				is_preferred = TRUE,
				available = TRUE,
				updated_at = CURRENT_TIMESTAMP;
		END;`,
		`CREATE TRIGGER extension_source_default_update_v2
		AFTER UPDATE OF source_id ON extensions
		WHEN NEW.source_id != 0 AND OLD.source_id IS NOT NEW.source_id AND NEW.package_name != ''
		  AND NOT EXISTS (
			SELECT 1 FROM repositories r
			WHERE r.id = NEW.repository_id
			  AND r.index_url = 'local:sideload'
			  AND NEW.apk_url != ''
		  )
		BEGIN
			UPDATE extension_source_variants
			SET is_preferred = FALSE, updated_at = CURRENT_TIMESTAMP
			WHERE repository_key = (SELECT repository_key FROM repositories WHERE id = NEW.repository_id)
			  AND package_name = NEW.package_name;
			INSERT INTO extension_source_variants
				(repository_key, package_name, source_id, extension_id, name, lang, icon_url,
				 content_type, supports_latest, base_url, is_preferred, available)
			SELECT r.repository_key, NEW.package_name, NEW.source_id, NEW.id, NEW.name, NEW.lang,
				NEW.icon_url, NEW.content_type, NEW.supports_latest, NEW.base_url, TRUE, TRUE
			FROM repositories r
			WHERE r.id = NEW.repository_id AND r.repository_key IS NOT NULL
			ON CONFLICT(repository_key, package_name, source_id) DO UPDATE SET
				extension_id = excluded.extension_id,
				name = excluded.name,
				lang = excluded.lang,
				icon_url = excluded.icon_url,
				content_type = excluded.content_type,
				supports_latest = excluded.supports_latest,
				base_url = excluded.base_url,
				is_preferred = TRUE,
				available = TRUE,
				updated_at = CURRENT_TIMESTAMP;
		END;`,
	)
	script = append(script,
		`CREATE TRIGGER mihon_source_relink_insert_v2
		AFTER INSERT ON extensions
		WHEN NEW.source_id != 0 AND NEW.package_name != ''
		 AND EXISTS (
			SELECT 1 FROM repositories owner_repo
			WHERE owner_repo.id = NEW.repository_id
			  AND (owner_repo.index_url != 'local:sideload' OR NEW.apk_url = '')
		 )
		BEGIN
			UPDATE media_sources
			SET extension_id = NEW.id,
				extension_name = NEW.name,
				package_name = NEW.package_name,
				repository_key = COALESCE(repository_key, (
					SELECT r.repository_key FROM repositories r WHERE r.id = NEW.repository_id
				)),
				repository_name = COALESCE(repository_name, (
					SELECT COALESCE(NULLIF(r.name, ''), r.index_url)
					FROM repositories r WHERE r.id = NEW.repository_id
				)),
				extension_removed_at = NULL
			WHERE kind = 'extension'
			  AND package_name = NEW.package_name
			  AND extension_id IS NULL
			  AND legacy_source_id = NEW.source_id
			  AND (
				  repository_key = (SELECT repository_key FROM repositories WHERE id = NEW.repository_id)
				  OR (
					  repository_key IS NULL
					  AND (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = NEW.package_name) = 1
				  )
			  )
			  AND NOT EXISTS (
				  SELECT 1 FROM media_sources existing
				  WHERE existing.id != media_sources.id
					AND existing.kind = 'extension'
					AND existing.package_name = NEW.package_name
					AND existing.external_id = media_sources.external_id
					AND COALESCE(existing.legacy_source_id, 0) = COALESCE(media_sources.legacy_source_id, 0)
					AND (
						existing.repository_key = (SELECT repository_key FROM repositories WHERE id = NEW.repository_id)
						OR (existing.repository_key IS NULL AND media_sources.repository_key IS NULL)
					)
			  );
		END;`,
		`CREATE TRIGGER mihon_source_relink_source_id_v2
		AFTER UPDATE OF source_id ON extensions
		WHEN NEW.source_id != 0 AND NEW.source_id IS NOT OLD.source_id AND NEW.package_name != ''
		 AND EXISTS (
			SELECT 1 FROM repositories owner_repo
			WHERE owner_repo.id = NEW.repository_id
			  AND (owner_repo.index_url != 'local:sideload' OR NEW.apk_url = '')
		 )
		BEGIN
			UPDATE media_sources
			SET extension_id = NEW.id,
				extension_name = NEW.name,
				package_name = NEW.package_name,
				repository_key = COALESCE(repository_key, (
					SELECT r.repository_key FROM repositories r WHERE r.id = NEW.repository_id
				)),
				repository_name = COALESCE(repository_name, (
					SELECT COALESCE(NULLIF(r.name, ''), r.index_url)
					FROM repositories r WHERE r.id = NEW.repository_id
				)),
				extension_removed_at = NULL
			WHERE kind = 'extension'
			  AND package_name = NEW.package_name
			  AND extension_id IS NULL
			  AND legacy_source_id = NEW.source_id
			  AND (
				  repository_key = (SELECT repository_key FROM repositories WHERE id = NEW.repository_id)
				  OR (
					  repository_key IS NULL
					  AND (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = NEW.package_name) = 1
				  )
			  )
			  AND NOT EXISTS (
				  SELECT 1 FROM media_sources existing
				  WHERE existing.id != media_sources.id
					AND existing.kind = 'extension'
					AND existing.package_name = NEW.package_name
					AND existing.external_id = media_sources.external_id
					AND COALESCE(existing.legacy_source_id, 0) = COALESCE(media_sources.legacy_source_id, 0)
					AND (
						existing.repository_key = (SELECT repository_key FROM repositories WHERE id = NEW.repository_id)
						OR (existing.repository_key IS NULL AND media_sources.repository_key IS NULL)
					)
			  );
		END;`,

	)

	return strings.Join(script, "\n")
}

func repositoryIdentityFixtureCounts(t *testing.T, conn *sql.DB) [9]int {
	t.Helper()
	return [9]int{
		scalar[int](t, conn, "SELECT COUNT(*) FROM repositories"),
		scalar[int](t, conn, "SELECT COUNT(*) FROM extensions"),
		scalar[int](t, conn, "SELECT COUNT(*) FROM extension_source_variants"),
		scalar[int](t, conn, "SELECT COUNT(*) FROM media"),
		scalar[int](t, conn, "SELECT COUNT(*) FROM media_sources"),
		scalar[int](t, conn, "SELECT COUNT(*) FROM chapters"),
		scalar[int](t, conn, "SELECT COUNT(*) FROM reading_progress"),
		scalar[int](t, conn, "SELECT COUNT(*) FROM downloads"),
		scalar[int](t, conn, "SELECT COUNT(*) FROM media_folders"),
	}
}

func sqlString(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func TestRepositoryIdentitySyntheticRebuildRollsBackForeignKeyViolation(t *testing.T) {
	conn := openAt(t, filepath.Join(t.TempDir(), "repository-identity-rollback.db"), "0040_require_source_package_provenance.sql")
	mustExec(t, conn, `INSERT INTO repositories (id, index_url, name)
		VALUES (1, 'https://rollback.example/index.json', 'Rollback fixture')`)
	mustExec(t, conn, `CREATE TABLE synthetic_preserved_probe (
		id INTEGER PRIMARY KEY,
		payload TEXT NOT NULL
	)`)
	mustExec(t, conn, `INSERT INTO synthetic_preserved_probe (id, payload) VALUES (1, 'before rebuild')`)

	// Fail only after the transaction has already changed an existing table and
	// dropped another one. Both schema and data must return to their pre-rebuild state.
	script := `ALTER TABLE repositories ADD COLUMN migration_probe TEXT;
	UPDATE repositories SET migration_probe = 'partial' WHERE id = 1;
	DROP TABLE synthetic_preserved_probe;
	CREATE TABLE synthetic_fk_probe (
		id INTEGER PRIMARY KEY,
		media_id INTEGER NOT NULL REFERENCES media(id) ON DELETE CASCADE
	);
	INSERT INTO synthetic_fk_probe (id, media_id) VALUES (1, 999999);`
	if err := migrateRebuild(conn, "synthetic_repository_identity_failure.sql", script); err == nil {
		t.Fatal("rebuild with a broken foreign key unexpectedly succeeded")
	}

	if column := scalar[int](t, conn, `SELECT COUNT(*) FROM pragma_table_info('repositories') WHERE name = 'migration_probe'`); column != 0 {
		t.Fatal("failed synthetic rebuild kept the ALTER TABLE change")
	}
	if exists := scalar[int](t, conn, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'synthetic_preserved_probe'`); exists != 1 {
		t.Fatal("failed synthetic rebuild did not restore the table dropped inside its transaction")
	}
	if payload := scalar[string](t, conn, "SELECT payload FROM synthetic_preserved_probe WHERE id = 1"); payload != "before rebuild" {
		t.Fatalf("rollback changed preserved table data to %q", payload)
	}
	if exists := scalar[int](t, conn, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'synthetic_fk_probe'`); exists != 0 {
		t.Fatal("failed synthetic rebuild left its newly-created table behind")
	}
	if repositoryName := scalar[string](t, conn, "SELECT name FROM repositories WHERE id = 1"); repositoryName != "Rollback fixture" {
		t.Fatalf("rollback changed repository data to %q", repositoryName)
	}
	if recorded := scalar[int](t, conn, `SELECT COUNT(*) FROM schema_migrations WHERE name = 'synthetic_repository_identity_failure.sql'`); recorded != 0 {
		t.Fatal("failed synthetic rebuild was marked as applied")
	}
	if enabled := scalar[int](t, conn, "PRAGMA foreign_keys"); enabled != 1 {
		t.Fatalf("foreign keys were not restored after rollback: %d", enabled)
	}
	if legacyAlter := scalar[int](t, conn, "PRAGMA legacy_alter_table"); legacyAlter != 0 {
		t.Fatalf("legacy_alter_table was not restored after rollback: %d", legacyAlter)
	}
}


func TestRepositoryIdentitySyntheticRebuildRejectsCanonicalCollision(t *testing.T) {
	conn := openAt(t, filepath.Join(t.TempDir(), "repository-identity-collision.db"), "0040_require_source_package_provenance.sql")
	const firstURL = "https://EXAMPLE.com:443/index.min.json"
	const secondURL = "https://example.com/index.min.json"
	firstKey, err := repository.RepositoryIdentityKey(firstURL)
	if err != nil {
		t.Fatal(err)
	}
	secondKey, err := repository.RepositoryIdentityKey(secondURL)
	if err != nil {
		t.Fatal(err)
	}
	if firstKey != secondKey {
		t.Fatalf("fixture URLs should canonicalize to one identity: %q != %q", firstKey, secondKey)
	}
	mustExec(t, conn, `INSERT INTO repositories (id, index_url, name) VALUES
		(1, ?, 'Canonical duplicate A'),
		(2, ?, 'Canonical duplicate B')`, firstURL, secondURL)

	script := strings.Join([]string{
		"ALTER TABLE repositories ADD COLUMN repository_key TEXT;",
		fmt.Sprintf("UPDATE repositories SET repository_key = %s WHERE id = 1;", sqlString(firstKey)),
		fmt.Sprintf("UPDATE repositories SET repository_key = %s WHERE id = 2;", sqlString(secondKey)),
		"CREATE UNIQUE INDEX idx_repositories_repository_key ON repositories(repository_key);",
	}, "\n")
	if err := migrateRebuild(conn, "synthetic_repository_identity_collision.sql", script); err == nil {
		t.Fatal("canonical repository collision unexpectedly passed the unique-key preflight")
	}
	if column := scalar[int](t, conn, "SELECT COUNT(*) FROM pragma_table_info('repositories') WHERE name = 'repository_key'"); column != 0 {
		t.Fatal("canonical collision left the partially migrated repository_key column behind")
	}
	if recorded := scalar[int](t, conn, "SELECT COUNT(*) FROM schema_migrations WHERE name = 'synthetic_repository_identity_collision.sql'"); recorded != 0 {
		t.Fatal("canonical collision was recorded as an applied migration")
	}
	if count := scalar[int](t, conn, "SELECT COUNT(*) FROM repositories"); count != 2 {
		t.Fatalf("canonical collision changed repository rows: got %d, want 2", count)
	}
}


func TestRepositoryIdentityV2SyntheticSQLiteRebuildRollsBackLateForeignKeyViolation(t *testing.T) {
	conn := openAt(t, filepath.Join(t.TempDir(), "repository-identity-v2-rollback.db"), "0040_require_source_package_provenance.sql")

	repoAURL := "https://repo-a.example/index.min.json"
	repoBURL := "https://repo-b.example/index.min.json"
	repoAKey, err := repository.RepositoryIdentityKey(repoAURL)
	if err != nil {
		t.Fatal(err)
	}
	repoBKey, err := repository.RepositoryIdentityKey(repoBURL)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, `INSERT INTO repositories (id, index_url, name) VALUES
		(1, ?, 'Repository A'),
		(2, ?, 'Repository B'),
		(3, 'local:sideload', 'Sideloaded')`, repoAURL, repoBURL)
	mustExec(t, conn, `INSERT INTO extensions
		(id, repository_id, package_name, name, version, content_type, lang, apk_url, source_id)
		VALUES (10, 1, 'org.example.rollback', 'Rollback Extension', '1', 'manga', 'en', 'https://repo-a.example/a.apk', 701)`)
	mustExec(t, conn, `UPDATE extensions
		SET installed = TRUE, jar_path = '/cache/rollback-extension.apk', installed_version = '1'
		WHERE id = 10`)
	mustExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title)
		VALUES (1, 'Rollback Extension', '/rollback', 'manga', 'Rollback Title')`)
	mustExec(t, conn, `INSERT INTO media_sources
		(id, media_id, kind, extension_id, extension_name, package_name, external_id, title, priority, legacy_source_id)
		VALUES (100, 1, 'extension', 10, 'Rollback Extension', 'org.example.rollback', '/rollback', 'Rollback Title', 0, 701)`)
	mustExec(t, conn, `INSERT INTO chapters
		(id, media_id, source_id, external_id, title, number)
		VALUES (200, 1, 100, '/rollback/chapter-1', 'Rollback Chapter 1', 1)`)

	before := repositoryIdentityFixtureCounts(t, conn)
	repoKeys := map[int64]string{
		1: repoAKey,
		2: repoBKey,
		3: repository.SideloadRepositoryKey,
	}
	script := syntheticRepositoryIdentityV2Script(repoKeys) + `
	INSERT INTO chapters (id, media_id, source_id, external_id, number)
	VALUES (9999, 999999, 999999, '/late-fk-failure', 1);`

	if err := migrateRebuild(conn, "synthetic_repository_identity_v2_failure.sql", script); err == nil {
		t.Fatal("full composite rebuild with a late foreign-key violation unexpectedly succeeded")
	}

	after := repositoryIdentityFixtureCounts(t, conn)
	if before != after {
		t.Fatalf("late rebuild failure changed fixture row counts: before=%v after=%v", before, after)
	}

	var repositoryURL, repositoryName string
	if err := conn.QueryRow("SELECT index_url, name FROM repositories WHERE id = 1").Scan(&repositoryURL, &repositoryName); err != nil {
		t.Fatal(err)
	}
	if repositoryURL != repoAURL || repositoryName != "Repository A" {
		t.Fatalf("repository values changed during failed rebuild: url=%q name=%q", repositoryURL, repositoryName)
	}

	var extensionRepositoryID int64
	var extensionPackage, extensionName, extensionVersion, artifactPath string
	var extensionSourceID int64
	var installed bool
	var installedVersion sql.NullString
	if err := conn.QueryRow(`
		SELECT repository_id, package_name, name, version, source_id, installed, jar_path, installed_version
		FROM extensions WHERE id = 10
	`).Scan(&extensionRepositoryID, &extensionPackage, &extensionName, &extensionVersion,
		&extensionSourceID, &installed, &artifactPath, &installedVersion); err != nil {
		t.Fatal(err)
	}
	if extensionRepositoryID != 1 || extensionPackage != "org.example.rollback" ||
		extensionName != "Rollback Extension" || extensionVersion != "1" || extensionSourceID != 701 ||
		!installed || artifactPath != "/cache/rollback-extension.apk" ||
		!installedVersion.Valid || installedVersion.String != "1" {
		t.Fatalf("extension/install data changed during failed rebuild: repo=%d package=%q name=%q version=%q source=%d installed=%v artifact=%q installedVersion=%+v",
			extensionRepositoryID, extensionPackage, extensionName, extensionVersion, extensionSourceID,
			installed, artifactPath, installedVersion)
	}

	var sourceExtensionID int64
	var sourcePackage, sourceExternalID string
	if err := conn.QueryRow("SELECT extension_id, package_name, external_id FROM media_sources WHERE id = 100").
		Scan(&sourceExtensionID, &sourcePackage, &sourceExternalID); err != nil {
		t.Fatal(err)
	}
	if sourceExtensionID != 10 || sourcePackage != "org.example.rollback" || sourceExternalID != "/rollback" {
		t.Fatalf("media-source owner changed during failed rebuild: extension=%d package=%q external=%q",
			sourceExtensionID, sourcePackage, sourceExternalID)
	}

	var chapterMediaID, chapterSourceID int64
	var chapterExternalID, chapterTitle string
	var chapterNumber sql.NullFloat64
	if err := conn.QueryRow("SELECT media_id, source_id, external_id, title, number FROM chapters WHERE id = 200").
		Scan(&chapterMediaID, &chapterSourceID, &chapterExternalID, &chapterTitle, &chapterNumber); err != nil {
		t.Fatal(err)
	}
	if chapterMediaID != 1 || chapterSourceID != 100 || chapterExternalID != "/rollback/chapter-1" ||
		chapterTitle != "Rollback Chapter 1" || !chapterNumber.Valid || chapterNumber.Float64 != 1 {
		t.Fatalf("chapter row changed during failed rebuild: media=%d source=%d external=%q title=%q number=%+v",
			chapterMediaID, chapterSourceID, chapterExternalID, chapterTitle, chapterNumber)
	}
	for _, column := range []struct {
		table string
		name  string
	}{
		{table: "repositories", name: "repository_key"},
		{table: "repositories", name: "archived_at"},
		{table: "extensions", name: "runtime_id"},
		{table: "extension_source_variants", name: "repository_key"},
		{table: "media_sources", name: "repository_key"},
		{table: "media_sources", name: "repository_name"},
	} {
		if exists := scalar[int](t, conn, "SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?", column.table, column.name); exists != 0 {
			t.Errorf("failed full rebuild left %s.%s behind", column.table, column.name)
		}
	}
	for _, object := range []struct {
		kind string
		name string
	}{
		{kind: "index", name: "idx_repositories_repository_key"},
		{kind: "index", name: "idx_media_sources_repository_identity"},
		{kind: "trigger", name: "extension_source_variant_relink_insert_v2"},
		{kind: "trigger", name: "mihon_source_relink_insert_v2"},
	} {
		if exists := scalar[int](t, conn, "SELECT COUNT(*) FROM sqlite_master WHERE type = ? AND name = ?", object.kind, object.name); exists != 0 {
			t.Errorf("failed full rebuild left %s %s behind", object.kind, object.name)
		}
	}
	if legacyTrigger := scalar[int](t, conn, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name = 'extension_source_variant_relink'"); legacyTrigger != 1 {
		t.Fatalf("rollback did not restore the legacy trigger: count=%d", legacyTrigger)
	}
	if recorded := scalar[int](t, conn, "SELECT COUNT(*) FROM schema_migrations WHERE name = 'synthetic_repository_identity_v2_failure.sql'"); recorded != 0 {
		t.Fatal("failed full composite rebuild was recorded as applied")
	}
	if violations := scalar[int](t, conn, "SELECT COUNT(*) FROM pragma_foreign_key_check"); violations != 0 {
		t.Fatalf("rollback left %d foreign-key violations", violations)
	}
	if enabled := scalar[int](t, conn, "PRAGMA foreign_keys"); enabled != 1 {
		t.Fatalf("foreign keys were not restored after full rollback: %d", enabled)
	}
	if legacyAlter := scalar[int](t, conn, "PRAGMA legacy_alter_table"); legacyAlter != 0 {
		t.Fatalf("legacy_alter_table was not restored after full rollback: %d", legacyAlter)
	}
}
