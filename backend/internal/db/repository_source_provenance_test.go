package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/repository"
)

func TestRepositorySourceProvenanceMigrationBackfillsOnlyVerifiableOwners(t *testing.T) {
	conn := openAt(t, filepath.Join(t.TempDir(), "source-provenance.db"), "0040_require_source_package_provenance.sql")
	mustExec(t, conn, `INSERT INTO repositories (id, index_url, name) VALUES
		(1, 'https://repo-a.example/index.json', 'Repository A'),
		(2, 'https://repo-b.example/index.json', 'Repository B'),
		(3, 'local:sideload', 'Sideloaded')`)
	mustExec(t, conn, `INSERT INTO extensions
		(id, repository_id, package_name, name, version, content_type, lang, apk_url, source_id)
	VALUES
		(10, 1, 'org.example.a', 'Extension A', '1', 'manga', 'en', 'https://repo-a.example/a.apk', 501),
		(11, 2, 'org.example.b', 'Extension B', '1', 'manga', 'fr', 'https://repo-b.example/b.apk', 502),
		(12, 3, 'org.example.moved', 'Moved remote extension', '1', 'manga', 'en', 'https://old-repo.example/moved.apk', 503),
		(13, 3, 'org.example.local', 'Explicit sideload', '1', 'manga', 'en', '', 504)`)
	mustExec(t, conn, `UPDATE extension_source_variants
		SET lang = 'pt-BR'
		WHERE package_name = 'org.example.a' AND source_id = 501`)
	mustExec(t, conn, `UPDATE extension_source_variants
		SET extension_id = 10, name = 'Wrong package owner'
		WHERE package_name = 'org.example.b' AND source_id = 502`)
	mustExec(t, conn, `INSERT INTO extension_source_variants
		(package_name, source_id, extension_id, name, lang, content_type, supports_latest, base_url, is_preferred)
	VALUES ('org.example.orphan', 999, NULL, 'Unassigned variant', 'pt-BR', 'manga', 1, '', 0)`)
	mustExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title) VALUES
		(1, 'Extension A', '/a', 'manga', 'Source A'),
		(2, 'Mismatched package', '/b', 'manga', 'Mismatched source'),
		(3, 'Detached import', '/detached', 'manga', 'Detached source'),
		(4, 'Moved remote extension', '/moved', 'manga', 'Moved source'),
		(5, 'Explicit sideload', '/local', 'manga', 'Local source'),
		(6, 'Local file', 'local:6', 'manga', 'Local library source'),
		(9, 'Foreign snapshot', '/foreign-snapshot', 'manga', 'Foreign snapshot')`)
	mustExec(t, conn, `INSERT INTO media_sources
		(id, media_id, kind, extension_id, extension_name, package_name, external_id, title, priority, legacy_source_id)
	VALUES
		(100, 1, 'extension', 10, 'Extension A', 'org.example.a', '/a', 'Source A', 0, 501),
		(101, 2, 'extension', 10, 'Mismatched package', 'org.example.b', '/b', 'Mismatched source', 0, 502),
		(102, 3, 'extension', NULL, 'Detached import', 'org.example.a', '/detached', 'Detached source', 0, 501),
		(103, 4, 'extension', 12, 'Moved remote extension', 'org.example.moved', '/moved', 'Moved source', 0, 503),
		(104, 5, 'extension', 13, 'Explicit sideload', 'org.example.local', '/local', 'Local source', 0, 504),
		(105, 6, 'local', NULL, 'Local file', '', 'local:6', 'Local library source', 0, NULL)`)
	mustExec(t, conn, `INSERT INTO media_sources
		(id, media_id, kind, extension_id, extension_name, package_name, external_id, title, priority, legacy_source_id, extension_removed_at)
	VALUES (108, 9, 'extension', 10, 'Foreign snapshot', 'org.example.a', '/foreign-snapshot', 'Foreign snapshot', 0, 501, CURRENT_TIMESTAMP)`)

	if err := migrate(conn); err != nil {
		t.Fatalf("apply repository provenance migration: %v", err)
	}

	keyA, err := repository.RepositoryIdentityKey("https://repo-a.example/index.json")
	if err != nil { t.Fatal(err) }
	keyB, err := repository.RepositoryIdentityKey("https://repo-b.example/index.json")
	if err != nil { t.Fatal(err) }

	checkSource := func(id int64, wantKey, wantName string) {
		t.Helper()
		var key, name sql.NullString
		if err := conn.QueryRowContext(context.Background(),
			"SELECT repository_key, repository_name FROM media_sources WHERE id = ?", id).Scan(&key, &name); err != nil {
			t.Fatal(err)
		}
		if wantKey == "" {
			if key.Valid || name.Valid {
				t.Fatalf("media source %d acquired unprovenanced repository data: key=%+v name=%+v", id, key, name)
			}
			return
		}
		if !key.Valid || key.String != wantKey || !name.Valid || name.String != wantName {
			t.Fatalf("media source %d provenance = (%+v, %+v), want (%q, %q)", id, key, name, wantKey, wantName)
		}
	}
	checkSource(100, keyA, "Repository A")
	checkSource(101, "", "")
	checkSource(102, "", "")
	checkSource(103, "", "")
	checkSource(104, repository.SideloadRepositoryKey, "Sideloaded")
	checkSource(105, "", "")

	var variantA, mismatchedVariant, orphanVariant sql.NullString
	if err := conn.QueryRowContext(context.Background(), `
		SELECT
			(SELECT repository_key FROM extension_source_variants WHERE package_name = 'org.example.a' AND source_id = 501),
			(SELECT repository_key FROM extension_source_variants WHERE package_name = 'org.example.b' AND source_id = 502),
			(SELECT repository_key FROM extension_source_variants WHERE package_name = 'org.example.orphan' AND source_id = 999)
	`).Scan(&variantA, &mismatchedVariant, &orphanVariant); err != nil {
		t.Fatal(err)
	}
	if !variantA.Valid || variantA.String != keyA || mismatchedVariant.Valid || orphanVariant.Valid {
		t.Fatalf("variant provenance backfill = (%+v, %+v, %+v), want (repo A, NULL, NULL)", variantA, mismatchedVariant, orphanVariant)
	}

	// New writes and late relinks snapshot an exact owner; a known foreign key blocks relink.
	mustExec(t, conn, `INSERT INTO media (id, extension_name, external_id, content_type, title)
		VALUES (7, 'Imported A', '/late-a', 'manga', 'Late A'), (8, 'Foreign A', '/foreign-a', 'manga', 'Foreign A')`)
	mustExec(t, conn, `INSERT INTO media_sources
		(id, media_id, kind, extension_id, extension_name, package_name, external_id, title, priority, legacy_source_id, extension_removed_at)
	VALUES
		(106, 7, 'extension', NULL, 'Imported A', 'org.example.a', '/late-a', 'Late A', 0, 505, CURRENT_TIMESTAMP),
		(107, 8, 'extension', NULL, 'Foreign A', 'org.example.a', '/foreign-a', 'Foreign A', 0, 506, CURRENT_TIMESTAMP)`)
	mustExec(t, conn, "UPDATE media_sources SET repository_key = ?, repository_name = 'Repository B' WHERE id = 107", keyB)
	mustExec(t, conn, "UPDATE media_sources SET repository_key = ?, repository_name = 'Repository B' WHERE id = 108", keyB)

	q := sqlcgen.New(conn)
	if _, err := q.GetMediaSourceByIdentity(context.Background(), sqlcgen.GetMediaSourceByIdentityParams{
		PackageName: "org.example.a", ExternalID: "/foreign-a", LegacySourceID: 506,
	}); err != sql.ErrNoRows {
		t.Fatalf("identity lookup ignored a known foreign repository snapshot: %v", err)
	}
	if _, err := q.GetMediaSourceByIdentity(context.Background(), sqlcgen.GetMediaSourceByIdentityParams{
		PackageName: "org.example.a", ExternalID: "/late-a", LegacySourceID: 505,
	}); err != nil {
		t.Fatalf("legacy source with unknown repository snapshot should remain recoverable for a unique package: %v", err)
	}
	if _, err := q.GetMediaSourceByExtensionID(context.Background(), sqlcgen.GetMediaSourceByExtensionIDParams{
		ExtensionID: 10, ExternalID: "/foreign-snapshot", LegacySourceID: 501,
	}); err != sql.ErrNoRows {
		t.Fatalf("extension-ID lookup ignored a known foreign repository snapshot: %v", err)
	}
	if err := q.UpsertExtensionSourceVariant(context.Background(), sqlcgen.ExtensionSourceVariant{
		PackageName: "org.example.a", SourceID: 505,
		ExtensionID: sql.NullInt64{Int64: 10, Valid: true},
		Name: "Extension A", Lang: "pt-BR", ContentType: "manga",
	}); err != nil {
		t.Fatalf("upsert correctly-owned source variant: %v", err)
	}
	checkSource(106, keyA, "Repository A")
	var recoveredOwner sql.NullInt64
	if err := conn.QueryRowContext(context.Background(), "SELECT extension_id FROM media_sources WHERE id = 106").Scan(&recoveredOwner); err != nil {
		t.Fatal(err)
	}
	if !recoveredOwner.Valid || recoveredOwner.Int64 != 10 {
		t.Fatalf("unknown-provenance source was not relinked to its unique package owner: %+v", recoveredOwner)
	}
	var foreignOwner sql.NullInt64
	if err := conn.QueryRowContext(context.Background(), "SELECT extension_id FROM media_sources WHERE id = 107").Scan(&foreignOwner); err != nil {
		t.Fatal(err)
	}
	if foreignOwner.Valid {
		t.Fatalf("source with foreign repository snapshot was relinked to extension %d", foreignOwner.Int64)
	}

	// A variant whose stored repository differs from the title source cannot lend its language metadata.
	mustExec(t, conn, "UPDATE extension_source_variants SET repository_key = ? WHERE package_name = 'org.example.a' AND source_id = 501", keyB)
	rows, err := q.ListSourcesOfTitles(context.Background(), []int64{1})
	if err != nil || len(rows) != 1 {
		t.Fatalf("list source after repository mismatch: rows=%d err=%v", len(rows), err)
	}
	if !rows[0].ExtensionLang.Valid || rows[0].ExtensionLang.String != "en" {
		t.Fatalf("source borrowed foreign variant language: %+v; want extension fallback 'en'", rows[0].ExtensionLang)
	}
	foreignRows, err := q.ListSourcesOfTitles(context.Background(), []int64{9})
	if err != nil || len(foreignRows) != 1 {
		t.Fatalf("list source with foreign repository snapshot: rows=%d err=%v", len(foreignRows), err)
	}
	if foreignRows[0].Available || foreignRows[0].ExtensionLang.Valid || foreignRows[0].ExtensionIconURL.Valid {
		t.Fatalf("source with foreign repository snapshot borrowed extension metadata: %+v", foreignRows[0])
	}

	// Idempotent startup must not rewrite provenance or duplicate the migration record.
	if err := migrate(conn); err != nil {
		t.Fatalf("second migration pass: %v", err)
	}
	if applied := scalar[int](t, conn, "SELECT COUNT(*) FROM schema_migrations WHERE name = '0042_source_repository_provenance.sql'"); applied != 1 {
		t.Fatalf("provenance migration was recorded %d times, want one", applied)
	}
}


func TestRepositorySourceProvenanceMigrationRollsBackPartialDDL(t *testing.T) {
	conn := openAt(t, filepath.Join(t.TempDir(), "source-provenance-rollback.db"), "0041_repository_identity_foundation.sql")
	mustExec(t, conn, `CREATE TRIGGER media_source_repository_provenance_insert
		BEFORE INSERT ON media_sources
		BEGIN
			SELECT 1;
		END`)

	// 0042 adds two provenance columns and indexes before creating this trigger.
	// An existing trigger with the same name forces a late failure in that script.
	if err := migrate(conn); err == nil {
		t.Fatal("provenance migration unexpectedly replaced an existing trigger")
	}

	for _, column := range []struct {
		table string
		name  string
	}{
		{table: "extension_source_variants", name: "repository_key"},
		{table: "media_sources", name: "repository_key"},
		{table: "media_sources", name: "repository_name"},
	} {
		if exists := scalar[int](t, conn, `
			SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?
		`, column.table, column.name); exists != 0 {
			t.Errorf("failed provenance migration left %s.%s behind", column.table, column.name)
		}
	}
	for _, index := range []string{
		"idx_extension_source_variants_repository_identity",
		"idx_media_sources_repository_identity",
	} {
		if exists := scalar[int](t, conn,
			"SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?", index,
		); exists != 0 {
			t.Errorf("failed provenance migration left index %s behind", index)
		}
	}
	if applied := scalar[int](t, conn,
		"SELECT COUNT(*) FROM schema_migrations WHERE name = '0042_source_repository_provenance.sql'",
	); applied != 0 {
		t.Fatal("failed provenance migration was recorded as applied")
	}
	if existing := scalar[int](t, conn,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name = 'media_source_repository_provenance_insert'",
	); existing != 1 {
		t.Fatalf("pre-existing trigger changed during rollback: count=%d", existing)
	}
	if later := scalar[int](t, conn,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name = 'media_source_repository_provenance_update'",
	); later != 0 {
		t.Fatalf("trigger created after the collision survived rollback: count=%d", later)
	}
}
