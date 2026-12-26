package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/db/sqlcgen"
)

func openExtensionIdentityUpsertDB(t *testing.T, composite, withRuntimeID bool) (*sql.DB, *sqlcgen.Queries) {
	t.Helper()
	conn, err := OpenRaw(filepath.Join(t.TempDir(), "extension-identity.db"))
	if err != nil { t.Fatal(err) }
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = conn.Close() })

	if _, err := conn.Exec(`CREATE TABLE repositories (id INTEGER PRIMARY KEY, index_url TEXT NOT NULL, archived_at TIMESTAMP)`); err != nil {
		t.Fatalf("create repositories: %v", err)
	}
	for _, repository := range []struct { id int64; url string }{
		{1, "https://repo-a.example/index.json"},
		{2, "https://repo-b.example/index.json"},
		{3, "local:sideload"},
	} {
		if _, err := conn.Exec("INSERT INTO repositories (id,index_url) VALUES (?,?)", repository.id, repository.url); err != nil {
			t.Fatalf("insert repository %d: %v", repository.id, err)
		}
	}

	runtimeColumn := ""
	if withRuntimeID { runtimeColumn = "runtime_id TEXT NOT NULL UNIQUE, " }
	identityConstraint := "UNIQUE(package_name)"
	if composite { identityConstraint = "UNIQUE(repository_id, package_name)" }
	schema := `CREATE TABLE extensions (
		id INTEGER PRIMARY KEY,
		%s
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
		%s
	)`
	if _, err := conn.Exec(fmt.Sprintf(schema, runtimeColumn, identityConstraint)); err != nil {
		t.Fatalf("create extensions: %v", err)
	}
	return conn, sqlcgen.New(conn)
}

func extensionIdentityParams(repositoryID int64, packageName, name, version string) sqlcgen.UpsertExtensionParams {
	return sqlcgen.UpsertExtensionParams{
		RepositoryID: repositoryID, PackageName: packageName, Name: name, Version: version,
		ContentType: "manga", Lang: "en", ApkUrl: "https://" + name + ".example/extension.apk",
	}
}

func extensionIdentityScalar[T any](t *testing.T, conn *sql.DB, query string, args ...any) T {
	t.Helper()
	var value T
	if err := conn.QueryRow(query, args...).Scan(&value); err != nil { t.Fatalf("%s: %v", query, err) }
	return value
}

func TestExtensionIdentityUpsertsKeepLegacyConflictBehavior(t *testing.T) {
	ctx := context.Background()
	conn, q := openExtensionIdentityUpsertDB(t, false, false)
	first, err := q.UpsertExtension(ctx, extensionIdentityParams(1, "org.example.reader", "Reader-A", "1.0"))
	if err != nil { t.Fatalf("insert legacy extension: %v", err) }
	if _, err := q.UpsertExtension(ctx, extensionIdentityParams(2, "org.example.reader", "Reader-B", "2.0")); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("another repository took over the legacy row: %v", err)
	}
	sideloaded, err := q.UpsertSideloadedExtension(ctx, sqlcgen.UpsertSideloadedExtensionParams{
		RepositoryID: 3, PackageName: "org.example.reader", Name: "Reader-Local",
		Version: "unknown", ContentType: "manga", Lang: "en",
	})
	if err != nil { t.Fatalf("legacy sideload takeover: %v", err) }
	if sideloaded.ID != first.ID || sideloaded.RepositoryID != 3 {
		t.Fatalf("legacy takeover changed row identity unexpectedly: first=%+v sideloaded=%+v", first, sideloaded)
	}
	if count := extensionIdentityScalar[int](t, conn, "SELECT COUNT(*) FROM extensions WHERE package_name = ?", "org.example.reader"); count != 1 {
		t.Fatalf("legacy duplicate package rows = %d, want 1", count)
	}
}

func TestExtensionIdentityUpsertsPreserveLegacyRuntimeIDAndPreferGlobalKey(t *testing.T) {
	ctx := context.Background()
	conn, q := openExtensionIdentityUpsertDB(t, false, true)
	first, err := q.UpsertExtension(ctx, extensionIdentityParams(1, "org.example.reader", "Reader-A", "1.0"))
	if err != nil { t.Fatalf("insert legacy extension with runtime_id: %v", err) }
	originalRuntime := extensionIdentityScalar[string](t, conn, "SELECT runtime_id FROM extensions WHERE id = ?", first.ID)
	local, err := q.UpsertSideloadedExtension(ctx, sqlcgen.UpsertSideloadedExtensionParams{
		RepositoryID: 3, PackageName: first.PackageName, Name: "Reader-Local",
		Version: "unknown", ContentType: "manga", Lang: "en",
	})
	if err != nil { t.Fatalf("legacy sideload with runtime_id: %v", err) }
	if local.ID != first.ID || local.RepositoryID != 3 {
		t.Fatalf("legacy sideload did not preserve takeover row: %+v", local)
	}
	if got := extensionIdentityScalar[string](t, conn, "SELECT runtime_id FROM extensions WHERE id = ?", local.ID); got != originalRuntime {
		t.Fatalf("legacy takeover replaced runtime ID: before=%q after=%q", originalRuntime, got)
	}

	transitional, tq := openExtensionIdentityUpsertDB(t, true, true)
	if _, err := transitional.Exec(`CREATE UNIQUE INDEX idx_extensions_legacy_package ON extensions(package_name)`); err != nil {
		t.Fatalf("add transitional global key: %v", err)
	}
	if _, err := tq.UpsertExtension(ctx, extensionIdentityParams(1, "org.example.shared", "Reader-A", "1.0")); err != nil {
		t.Fatalf("insert under transitional constraints: %v", err)
	}
	if _, err := tq.UpsertExtension(ctx, extensionIdentityParams(2, "org.example.shared", "Reader-B", "1.0")); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("composite mode ignored still-active global key: %v", err)
	}
}

func TestExtensionIdentityUpsertsScopeRemoteAndSideloadRows(t *testing.T) {
	ctx := context.Background()
	conn, q := openExtensionIdentityUpsertDB(t, true, true)
	a, err := q.UpsertExtension(ctx, extensionIdentityParams(1, "org.example.shared", "Reader-A", "1.0"))
	if err != nil { t.Fatalf("insert repository A: %v", err) }
	b, err := q.UpsertExtension(ctx, extensionIdentityParams(2, "org.example.shared", "Reader-B", "1.0"))
	if err != nil { t.Fatalf("insert repository B with same package: %v", err) }
	if a.ID == b.ID { t.Fatalf("different repositories reused local row ID %d", a.ID) }
	runtimeA := extensionIdentityScalar[string](t, conn, "SELECT runtime_id FROM extensions WHERE id = ?", a.ID)
	runtimeB := extensionIdentityScalar[string](t, conn, "SELECT runtime_id FROM extensions WHERE id = ?", b.ID)
	if runtimeA == "" || runtimeB == "" || runtimeA == runtimeB { t.Fatalf("runtime IDs invalid or shared: A=%q B=%q", runtimeA, runtimeB) }
	if a.RuntimeID != runtimeA || b.RuntimeID != runtimeB { t.Fatalf("upsert results not hydrated: A=%q/%q B=%q/%q", a.RuntimeID, runtimeA, b.RuntimeID, runtimeB) }
	loadedA, err := q.GetExtension(ctx, a.ID)
	if err != nil { t.Fatalf("get hydrated A: %v", err) }
	if loadedA.RuntimeID != runtimeA { t.Fatalf("GetExtension runtime ID = %q, want %q", loadedA.RuntimeID, runtimeA) }
	listed, err := q.ListExtensionsByRepository(ctx, 2)
	if err != nil { t.Fatalf("list hydrated B: %v", err) }
	if len(listed) != 1 || listed[0].RuntimeID != runtimeB { t.Fatalf("list runtime IDs = %#v, want %q", listed, runtimeB) }

	aUpdated, err := q.UpsertExtension(ctx, extensionIdentityParams(1, "org.example.shared", "Reader-A-Updated", "2.0"))
	if err != nil { t.Fatalf("refresh repository A: %v", err) }
	if aUpdated.ID != a.ID { t.Fatalf("refresh changed A row ID: before=%d after=%d", a.ID, aUpdated.ID) }
	if got := extensionIdentityScalar[string](t, conn, "SELECT runtime_id FROM extensions WHERE id = ?", a.ID); got != runtimeA {
		t.Fatalf("refresh replaced A runtime ID: before=%q after=%q", runtimeA, got)
	}
	if got := extensionIdentityScalar[string](t, conn, "SELECT name FROM extensions WHERE id = ?", b.ID); got != "Reader-B" {
		t.Fatalf("refresh of A modified B: %q", got)
	}
	if count := extensionIdentityScalar[int](t, conn, "SELECT COUNT(*) FROM extensions WHERE package_name = ?", "org.example.shared"); count != 2 {
		t.Fatalf("remote duplicate package rows = %d, want 2", count)
	}

	sideloaded, err := q.UpsertSideloadedExtension(ctx, sqlcgen.UpsertSideloadedExtensionParams{
		RepositoryID: 3, PackageName: "org.example.shared", Name: "Reader-Local",
		Version: "unknown", ContentType: "manga", Lang: "en",
	})
	if err != nil { t.Fatalf("insert sideload row: %v", err) }
	if sideloaded.ID == a.ID || sideloaded.ID == b.ID {
		t.Fatalf("sideload reused a remote row: sideload=%d A=%d B=%d", sideloaded.ID, a.ID, b.ID)
	}
	sideloadRuntimeID := extensionIdentityScalar[string](t, conn, "SELECT runtime_id FROM extensions WHERE id = ?", sideloaded.ID)
	if sideloaded.RuntimeID != sideloadRuntimeID { t.Fatalf("sideload runtime ID = %q, want %q", sideloaded.RuntimeID, sideloadRuntimeID) }
	sideloadedUpdated, err := q.UpsertSideloadedExtension(ctx, sqlcgen.UpsertSideloadedExtensionParams{
		RepositoryID: 3, PackageName: "org.example.shared", Name: "Reader-Local-Updated",
		Version: "2.0-local", ContentType: "manga", Lang: "pt-br",
	})
	if err != nil { t.Fatalf("refresh sideload row: %v", err) }
	if sideloadedUpdated.ID != sideloaded.ID { t.Fatalf("sideload refresh changed row ID: %d -> %d", sideloaded.ID, sideloadedUpdated.ID) }
	if got := extensionIdentityScalar[string](t, conn, "SELECT runtime_id FROM extensions WHERE id = ?", sideloaded.ID); got != sideloadRuntimeID {
		t.Fatalf("sideload refresh replaced runtime ID: before=%q after=%q", sideloadRuntimeID, got)
	}
	if got := extensionIdentityScalar[string](t, conn, "SELECT version FROM extensions WHERE id = ?", a.ID); got != "2.0" { t.Fatalf("sideload changed remote A: %q", got) }
	if got := extensionIdentityScalar[string](t, conn, "SELECT version FROM extensions WHERE id = ?", b.ID); got != "1.0" { t.Fatalf("sideload changed remote B: %q", got) }
	if got := extensionIdentityScalar[string](t, conn, "SELECT name FROM extensions WHERE id = ?", sideloaded.ID); got != "Reader-Local-Updated" {
		t.Fatalf("sideload row did not refresh: %q", got)
	}
	if count := extensionIdentityScalar[int](t, conn, "SELECT COUNT(*) FROM extensions WHERE package_name = ?", "org.example.shared"); count != 3 {
		t.Fatalf("remote + sideload rows = %d, want 3", count)
	}
}

func TestCompositeExtensionIdentityUpsertsRejectNamespaceMismatch(t *testing.T) {
	ctx := context.Background()
	_, q := openExtensionIdentityUpsertDB(t, true, true)
	if _, err := q.UpsertExtension(ctx, extensionIdentityParams(3, "org.example.invalid", "Invalid", "1.0")); !errors.Is(err, sqlcgen.ErrExtensionIdentityRepositoryMismatch) {
		t.Fatalf("remote upsert accepted sideload namespace: %v", err)
	}
	if _, err := q.UpsertSideloadedExtension(ctx, sqlcgen.UpsertSideloadedExtensionParams{
		RepositoryID: 1, PackageName: "org.example.invalid", Name: "Invalid",
		Version: "1.0", ContentType: "manga", Lang: "en",
	}); !errors.Is(err, sqlcgen.ErrExtensionIdentityRepositoryMismatch) {
		t.Fatalf("sideload upsert accepted remote namespace: %v", err)
	}
}

func TestCompositeExtensionIdentityUpsertsWorkWithoutRuntimeID(t *testing.T) {
	ctx := context.Background()
	conn, q := openExtensionIdentityUpsertDB(t, true, false)
	first, err := q.UpsertExtension(ctx, extensionIdentityParams(1, "org.example.reader", "Reader", "1.0"))
	if err != nil { t.Fatalf("insert without runtime_id: %v", err) }
	second, err := q.UpsertExtension(ctx, extensionIdentityParams(2, "org.example.reader", "Reader-Other", "1.0"))
	if err != nil { t.Fatalf("insert duplicate package without runtime_id: %v", err) }
	if first.ID == second.ID { t.Fatalf("composite rows reused local ID %d", first.ID) }
	if count := extensionIdentityScalar[int](t, conn, "SELECT COUNT(*) FROM extensions WHERE package_name = ?", "org.example.reader"); count != 2 {
		t.Fatalf("composite rows without runtime_id = %d, want 2", count)
	}
}
