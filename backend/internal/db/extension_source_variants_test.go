package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/repository"
)

func TestUnavailableImportedVariantRelinksByRetainedIdentity(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		catalogExistsBefore  bool
	}{
		{name: "new catalog variant", catalogExistsBefore: false},
		{name: "existing catalog variant updated on reinstall", catalogExistsBefore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := Open(filepath.Join(t.TempDir(), "variants.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			ctx := context.Background()
			q := sqlcgen.New(conn)

			repoURL := "https://repo.example/index.min.json"
			repoKey, err := repository.RepositoryIdentityKey(repoURL)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(ctx, `INSERT INTO repositories (id, index_url, repository_key) VALUES (1, ?, ?)`, repoURL, repoKey); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO extensions
					(id, repository_id, package_name, name, version, content_type, lang, apk_url, installed, source_id)
				VALUES (1, 1, 'org.example.multilang', 'Example Multi-language', '1', 'manga', 'en', 'https://repo.example/extension.apk', TRUE, 11001)
			`); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO media (id, extension_name, external_id, content_type, title)
				VALUES (1, 'Unavailable Example Multi-language', '/same-entry', 'manga', 'Saved Portuguese work')
			`); err != nil {
				t.Fatal(err)
			}
			var sourceID int64
			if err := conn.QueryRowContext(ctx, `
				INSERT INTO media_sources
					(id, media_id, kind, extension_id, extension_name, package_name, external_id, title,
					 priority, extension_removed_at, legacy_source_id)
				VALUES (10, 1, 'extension', NULL, 'Unavailable Example Multi-language', 'org.example.multilang', '/same-entry',
				        'Saved Portuguese work', 0, CURRENT_TIMESTAMP, 22002)
				RETURNING id
			`).Scan(&sourceID); err != nil {
				t.Fatal(err)
			}

			variant := sqlcgen.ExtensionSourceVariant{
				PackageName: "org.example.multilang",
				SourceID: 22002,
				Name: "Example Multi-language",
				Lang: "pt-BR",
				IconUrl: sql.NullString{String: "https://repo.example/icon.png", Valid: true},
				ContentType: "manga",
				SupportsLatest: true,
				BaseUrl: "https://example.test",
				IsPreferred: false,
			}
			if tc.catalogExistsBefore {
				// A previously discovered catalog entry has lost its extension row.
				if err := q.UpsertExtensionSourceVariant(ctx, variant); err != nil {
					t.Fatal(err)
				}
				variant.ExtensionID = sql.NullInt64{}
			}
			variant.ExtensionID = sql.NullInt64{Int64: 1, Valid: true}
			if err := q.UpsertExtensionSourceVariant(ctx, variant); err != nil {
				t.Fatal(err)
			}

			var extensionID sql.NullInt64
			var packageName, extensionName string
			var removedAt sql.NullTime
			if err := conn.QueryRowContext(ctx, `
				SELECT extension_id, package_name, extension_name, extension_removed_at
				FROM media_sources WHERE id = ?
			`, sourceID).Scan(&extensionID, &packageName, &extensionName, &removedAt); err != nil {
				t.Fatal(err)
			}
			if !extensionID.Valid || extensionID.Int64 != 1 {
				t.Fatalf("reinstalled variant extension_id = %+v, want 1", extensionID)
			}
			if packageName != "org.example.multilang" {
				t.Fatalf("reinstalled variant package_name = %q", packageName)
			}
			if extensionName != "Example Multi-language" {
				t.Fatalf("reinstalled variant name = %q", extensionName)
			}
			if removedAt.Valid {
				t.Fatalf("reinstalled variant still has extension_removed_at = %v", removedAt.Time)
			}

			rows, err := q.ListSourcesOfTitles(ctx, []int64{1})
			if err != nil || len(rows) != 1 {
				t.Fatalf("list restored source metadata: %d rows, %v", len(rows), err)
			}
			if !rows[0].Available {
				t.Fatal("reinstalled Portuguese source is not marked available")
			}
			if !rows[0].ExtensionLang.Valid || rows[0].ExtensionLang.String != "pt-BR" {
				t.Fatalf("reinstalled source language = %+v, want pt-BR", rows[0].ExtensionLang)
			}
			if !rows[0].ExtensionIconURL.Valid || rows[0].ExtensionIconURL.String != "https://repo.example/icon.png" {
				t.Fatalf("reinstalled source icon = %+v", rows[0].ExtensionIconURL)
			}
		})
	}
}


func TestUnavailableImportedVariantWithoutPackageIsNotGuessed(t *testing.T) {
	conn, err := Open(filepath.Join(t.TempDir(), "ambiguous-variant.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx := context.Background()
	q := sqlcgen.New(conn)

	repoURL := "https://repo.example/index.min.json"
	repoKey, err := repository.RepositoryIdentityKey(repoURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO repositories (id, index_url, repository_key) VALUES (1, ?, ?)`, repoURL, repoKey); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO extensions
			(id, repository_id, package_name, name, version, content_type, lang, apk_url, installed, source_id)
		VALUES (1, 1, 'org.example.multilang', 'Example Multi-language', '1', 'manga', 'en', 'https://repo.example/extension.apk', TRUE, 11001)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO media (id, extension_name, external_id, content_type, title)
		VALUES (1, 'Unavailable Source #22002', '/same-entry', 'manga', 'Saved Portuguese work')
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO media_sources
			(id, media_id, kind, extension_id, extension_name, package_name, external_id, title,
			 priority, extension_removed_at, legacy_source_id)
		VALUES (10, 1, 'extension', NULL, 'Unavailable Source #22002', '', '/same-entry',
		        'Saved Portuguese work', 0, CURRENT_TIMESTAMP, 22002)
	`); err != nil {
		t.Fatal(err)
	}

	if err := q.UpsertExtensionSourceVariant(ctx, sqlcgen.ExtensionSourceVariant{
		PackageName: "org.example.multilang",
		SourceID: 22002,
		ExtensionID: sql.NullInt64{Int64: 1, Valid: true},
		Name: "Example Multi-language",
		Lang: "pt-BR",
		ContentType: "manga",
		IsPreferred: false,
	}); err != nil {
		t.Fatal(err)
	}

	var extensionID sql.NullInt64
	var packageName string
	var removedAt sql.NullTime
	if err := conn.QueryRowContext(ctx, `
		SELECT extension_id, package_name, extension_removed_at
		FROM media_sources WHERE id = 10
	`).Scan(&extensionID, &packageName, &removedAt); err != nil {
		t.Fatal(err)
	}
	if extensionID.Valid || packageName != "" || !removedAt.Valid {
		t.Fatalf("package-less imported source was guessed into extension %v/%q (removedAt=%+v); it must stay unassigned",
			extensionID, packageName, removedAt)
	}
}

func TestExtensionInstallDoesNotGuessPackageLessImportedSource(t *testing.T) {
	conn, err := Open(filepath.Join(t.TempDir(), "late-extension.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx := context.Background()

	if _, err := conn.ExecContext(ctx, `INSERT INTO repositories (id, index_url) VALUES (1, 'https://repo.example/index.min.json')`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO media (id, extension_name, external_id, content_type, title)
		VALUES (1, 'Unavailable Source #22002', '/same-entry', 'manga', 'Saved Portuguese work')
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO media_sources
			(id, media_id, kind, extension_id, extension_name, package_name, external_id, title,
			 priority, extension_removed_at, legacy_source_id)
		VALUES (10, 1, 'extension', NULL, 'Unavailable Source #22002', '', '/same-entry',
		        'Saved Portuguese work', 0, CURRENT_TIMESTAMP, 22002)
	`); err != nil {
		t.Fatal(err)
	}

	// Installing an extension with the same numeric source ID is not enough to
	// recover repository provenance for a package-less imported row.
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO extensions
			(id, repository_id, package_name, name, version, content_type, lang, apk_url, installed, source_id)
		VALUES (1, 1, 'org.example.multilang', 'Example Multi-language', '1', 'manga', 'en',
		        'https://repo.example/extension.apk', TRUE, 22002)
	`); err != nil {
		t.Fatal(err)
	}

	var extensionID sql.NullInt64
	var packageName string
	var removedAt sql.NullTime
	if err := conn.QueryRowContext(ctx, `
		SELECT extension_id, package_name, extension_removed_at
		FROM media_sources WHERE id = 10
	`).Scan(&extensionID, &packageName, &removedAt); err != nil {
		t.Fatal(err)
	}
	if extensionID.Valid || packageName != "" || !removedAt.Valid {
		t.Fatalf("package-less imported source was guessed during extension install: extension=%+v package=%q removedAt=%+v",
			extensionID, packageName, removedAt)
	}
}

func TestUpsertExtensionSourceVariantRejectsMismatchedOwnerPackage(t *testing.T) {
	conn, err := Open(filepath.Join(t.TempDir(), "variant-owner.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx := context.Background()
	q := sqlcgen.New(conn)

	for _, repo := range []struct {
		id  int64
		url string
		pkg string
	}{
		{1, "https://owner-a.example/index.json", "org.example.owner.a"},
		{2, "https://owner-b.example/index.json", "org.example.owner.b"},
	} {
		key, err := repository.RepositoryIdentityKey(repo.url)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO repositories (id, index_url, repository_key) VALUES (?, ?, ?)", repo.id, repo.url, key); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO extensions (id, repository_id, package_name, name, version, content_type, lang, apk_url)
			VALUES (?, ?, ?, ?, '1.0', 'manga', 'en', 'https://example.invalid/reader.apk')
		`, repo.id, repo.id, repo.pkg, repo.pkg); err != nil {
			t.Fatal(err)
		}
	}

	mismatch := sqlcgen.ExtensionSourceVariant{
		PackageName: "org.example.owner.a",
		SourceID: 77,
		ExtensionID: sql.NullInt64{Int64: 2, Valid: true},
		Name: "Wrong owner",
		Lang: "en",
		ContentType: "manga",
	}
	if err := q.UpsertExtensionSourceVariant(ctx, mismatch); !errors.Is(err, sqlcgen.ErrExtensionSourceVariantOwnerMismatch) {
		t.Fatalf("mismatched variant owner error = %v, want ErrExtensionSourceVariantOwnerMismatch", err)
	}
	if count := func() int {
		var n int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM extension_source_variants").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}(); count != 0 {
		t.Fatalf("mismatched variant upsert wrote %d rows", count)
	}

	valid := mismatch
	valid.ExtensionID = sql.NullInt64{Int64: 1, Valid: true}
	valid.Name = "Correct owner"
	if err := q.UpsertExtensionSourceVariant(ctx, valid); err != nil {
		t.Fatalf("valid extension variant upsert: %v", err)
	}
	stored, err := q.GetExtensionSourceVariantByExtensionID(ctx, 1, 77)
	if err != nil || stored.PackageName != "org.example.owner.a" || stored.ExtensionID.Int64 != 1 {
		t.Fatalf("valid variant owner was not persisted: %+v, %v", stored, err)
	}
}



func TestExtensionSourceVariantReadersRespectRepositoryProvenance(t *testing.T) {
	ctx := context.Background()
	conn, q, keyA, keyB := openRepositoryScopedSourceIdentityDB(t)

	// Same package in A and B: a row claiming A but linked to B is foreign.
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO extension_source_variants
			(repository_key, package_name, source_id, extension_id, name, lang, content_type, available)
		VALUES (?, 'org.example.shared', 777, 20, 'Foreign snapshot', 'pt-BR', 'manga', TRUE)
	`, keyA); err != nil {
		t.Fatal(err)
	}
	if _, err := q.GetExtensionSourceVariantByExtensionID(ctx, 20, 777); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("extension B borrowed repository A's variant: %v", err)
	}
	listB, err := q.ListExtensionSourceVariants(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, variant := range listB {
		if variant.SourceID == 777 {
			t.Fatalf("extension B list exposed foreign repository A metadata: %+v", variant)
		}
	}
	if _, err := q.GetExtensionSourceVariant(ctx, "org.example.shared", 777); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("package-only lookup selected one of two repository owners: %v", err)
	}

	// A detached NULL-key row is recoverable only while its package is unique.
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO extension_source_variants
			(repository_key, package_name, source_id, extension_id, name, lang, content_type, available)
		VALUES (NULL, 'org.example.unique', 888, NULL, 'Legacy unknown', 'en', 'manga', TRUE)
	`); err != nil {
		t.Fatal(err)
	}
	legacy, err := q.GetExtensionSourceVariant(ctx, "org.example.unique", 888)
	if err != nil || legacy.ExtensionID.Valid || legacy.RepositoryKey.Valid {
		t.Fatalf("unique NULL-provenance legacy variant = %+v, %v", legacy, err)
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO extension_source_variants
			(repository_key, package_name, source_id, extension_id, name, lang, content_type, available)
		VALUES (?, 'org.example.unique', 889, NULL, 'Foreign unique snapshot', 'pt-BR', 'manga', TRUE)
	`, keyB); err != nil {
		t.Fatal(err)
	}
	if _, err := q.GetExtensionSourceVariant(ctx, "org.example.unique", 889); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unique package reader accepted a known foreign repository snapshot: %v", err)
	}

	// A remote extension moved to Sideloaded keeps its historical repository key.
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO repositories (id, index_url, repository_key) VALUES (3, 'local:sideload', ?)
	`, repository.SideloadRepositoryKey); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO extensions (id, repository_id, package_name, apk_url)
		VALUES (40, 3, 'org.example.moved', 'historical-remote.apk'),
		       (41, 3, 'org.example.explicit', '')
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO extension_source_variants
			(repository_key, package_name, source_id, extension_id, name, lang, content_type, available)
		VALUES (?, 'org.example.moved', 900, 40, 'Retained remote origin', 'pt-BR', 'manga', TRUE),
		       (?, 'org.example.explicit', 901, 41, 'Wrong explicit sideload origin', 'pt-BR', 'manga', TRUE)
	`, keyA, keyA); err != nil {
		t.Fatal(err)
	}
	moved, err := q.GetExtensionSourceVariantByExtensionID(ctx, 40, 900)
	if err != nil || moved.Name != "Retained remote origin" || !moved.RepositoryKey.Valid || moved.RepositoryKey.String != keyA {
		t.Fatalf("moved remote extension lost its retained origin variant: %+v, %v", moved, err)
	}
	if _, err := q.GetExtensionSourceVariantByExtensionID(ctx, 41, 901); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("explicit sideload extension accepted a foreign repository variant: %v", err)
	}
}

// sourceVariantSchemaCountingDB counts the one schema probe that selects the
// source-variant conflict target. Other SQL continues through the embedded DB.
type sourceVariantSchemaCountingDB struct {
	*sql.DB
	indexListQueries int
}

func (db *sourceVariantSchemaCountingDB) QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	if strings.Contains(query, "pragma_index_list('extension_source_variants')") {
		db.indexListQueries++
	}
	return db.DB.QueryContext(ctx, query, args...)
}

func TestExtensionSourceVariantIdentityModeIsCachedAcrossTransactions(t *testing.T) {
	ctx := context.Background()
	conn, err := Open(filepath.Join(t.TempDir(), "variant-schema-cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	repoURL := "https://variant-cache.example/index.json"
	repoKey, err := repository.RepositoryIdentityKey(repoURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO repositories (id, index_url, repository_key)
		VALUES (1, ?, ?)
	`, repoURL, repoKey); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO extensions
			(id, repository_id, package_name, name, version, content_type, lang, apk_url)
		VALUES
			(1, 1, 'org.example.variant-cache', 'Variant cache', '1.0', 'manga', 'en', 'https://example.invalid/reader.apk')
	`); err != nil {
		t.Fatal(err)
	}

	countingDB := &sourceVariantSchemaCountingDB{DB: conn}
	q := sqlcgen.New(countingDB)
	for i := int64(10); i < 13; i++ {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		variantQueries := q.WithTx(tx)
		err = variantQueries.UpsertExtensionSourceVariant(ctx, sqlcgen.ExtensionSourceVariant{
			PackageName: "org.example.variant-cache",
			SourceID:    i,
			ExtensionID: sql.NullInt64{Int64: 1, Valid: true},
			Name:        "Variant cache",
			Lang:        "en",
			ContentType: "manga",
			IsPreferred: i == 10,
		})
		if err != nil {
			_ = tx.Rollback()
			t.Fatalf("upsert source variant %d: %v", i, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit source variant %d: %v", i, err)
		}
	}

	if countingDB.indexListQueries != 1 {
		t.Fatalf("source-variant schema probes = %d, want 1 across three transactions", countingDB.indexListQueries)
	}
}
