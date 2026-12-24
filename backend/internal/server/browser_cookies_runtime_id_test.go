package server

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
)

func openBrowserCookiesValidationQueries(t *testing.T, withRuntimeID bool) (*sql.DB, *sqlcgen.Queries) {
	t.Helper()
	conn, err := db.OpenRaw(filepath.Join(t.TempDir(), "browser-cookies.db"))
	if err != nil { t.Fatal(err) }
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = conn.Close() })

	runtimeColumn := ""
	runtimeColumnList := ""
	runtimeValue := ""
	if withRuntimeID {
		runtimeColumn = ", runtime_id TEXT NOT NULL UNIQUE"
		runtimeColumnList = ", runtime_id"
		runtimeValue = ", ?"
	}
	schema := fmt.Sprintf(`CREATE TABLE extensions (
		id INTEGER PRIMARY KEY,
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
		needs_update BOOLEAN,
		is_nsfw BOOLEAN NOT NULL DEFAULT FALSE,
		supports_latest BOOLEAN NOT NULL DEFAULT TRUE,
		source_id INTEGER NOT NULL DEFAULT 0,
		base_url TEXT NOT NULL DEFAULT ''%%s,
		UNIQUE(repository_id, package_name)
	)`, runtimeColumn)
	if _, err := conn.Exec(schema); err != nil { t.Fatalf("create extensions schema: %v", err) }

	insert := "INSERT INTO extensions (id, repository_id, package_name, name, version, content_type, lang"+runtimeColumnList+") VALUES (?, ?, ?, ?, ?, ?, ?"+runtimeValue+")"
	rows := []struct{
		id int64
		repositoryID int64
		packageName string
		name string
		runtimeID string
	}{
		{42, 1, "org.example.unique", "Unique Reader", "8b24a6af-3d2e-4a43-8d2d-28f9b9b2edaa"},
		{43, 1, "org.example.shared", "Shared Reader A", "c2f7f1e4-9d8a-4d55-8b4d-4f7f98ea7f01"},
		{44, 2, "org.example.shared", "Shared Reader B", "d3a8f2e5-1c9b-4e66-9c5e-5a8f09fb8012"},
	}
	for _, row := range rows {
		args := []any{row.id,row.repositoryID,row.packageName,row.name,"1.0","manga","en"}
		if withRuntimeID { args=append(args,row.runtimeID) }
		if _, err := conn.Exec(insert,args...); err != nil { t.Fatalf("insert extension %d: %v",row.id,err) }
	}
	return conn, sqlcgen.New(conn)
}

func TestValidateBrowserCookiesExtensionAcceptsPersistedAndLegacyRuntimeIDs(t *testing.T) {
	ctx := context.Background()
	_, q := openBrowserCookiesValidationQueries(t, true)
	valid := []string{
		"8b24a6af-3d2e-4a43-8d2d-28f9b9b2edaa",
		"8b24a6af-3d2e-4a43-8d2d-28f9b9b2edaa@1234",
		"ext-42",
		"ext-42@1234",
		"org.example.unique",
	}
	for _, id := range valid {
		if err := validateBrowserCookiesExtension(ctx,q,id); err != nil {
			t.Errorf("validateBrowserCookiesExtension(%q): %v",id,err)
		}
	}
	invalid := []string{
		"8b24a6af-3d2e-4a43-8d2d-28f9b9b2edff",
		"8b24a6af-3d2e-4a43-8d2d-28f9b9b2edaa@0",
		"not-a-runtime-id",
		"org.example.shared",
	}
	for _, id := range invalid {
		if err := validateBrowserCookiesExtension(ctx,q,id); err == nil {
			t.Errorf("validateBrowserCookiesExtension(%q) unexpectedly succeeded",id)
		}
	}
}

func TestValidateBrowserCookiesExtensionKeepsLegacyDatabaseCompatibility(t *testing.T) {
	ctx := context.Background()
	_, q := openBrowserCookiesValidationQueries(t, false)
	for _, id := range []string{"ext-42","ext-42@1234","org.example.unique"} {
		if err := validateBrowserCookiesExtension(ctx,q,id); err != nil {
			t.Errorf("legacy validateBrowserCookiesExtension(%q): %v",id,err)
		}
	}
	if err := validateBrowserCookiesExtension(ctx,q,"8b24a6af-3d2e-4a43-8d2d-28f9b9b2edaa"); err == nil || err == sql.ErrNoRows {
		t.Fatalf("UUID without persisted runtime_id column must not be accepted: %v",err)
	}
}
