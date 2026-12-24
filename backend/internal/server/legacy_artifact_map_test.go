package server

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"tsunagu/backend/internal/db"
)

func TestBuildLegacyArtifactRuntimeIDsRequiresOneDatabaseRow(t *testing.T) {
	rows := []legacyArtifactExtensionRow{
		{id: 42, packageName: "reader.one", packageCount: 1},
		{id: 91, packageName: "reader.two", packageCount: 1},
		{id: 105, packageName: "reader.duplicate", packageCount: 2},
		{id: 106, packageName: "reader.duplicate", packageCount: 2},
		{id: 107, packageName: "reader.invalid/id", packageCount: 1},
		{id: 0, packageName: "reader.zero", packageCount: 1},
		{id: 108, packageName: "reader.one", packageCount: 1},
	}
	got := buildLegacyArtifactRuntimeIDs(rows)
	want := map[string]string{"reader.two": "ext-91"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("legacy runtime map = %#v, want %#v", got, want)
	}
}

func TestEncodeLegacyArtifactRuntimeIDMapIsDeterministic(t *testing.T) {
	got := string(encodeLegacyArtifactRuntimeIDMap(map[string]string{
		"reader.two": "ext-91",
		"reader.one": "ext-42",
	}))
	want := "reader.one\text-42\nreader.two\text-91\n"
	if got != want {
		t.Fatalf("encoded map = %q, want %q", got, want)
	}
}

func TestCreateLegacyArtifactRuntimeIDMapUsesRealSQLiteInstalledState(t *testing.T) {
	root := t.TempDir()
	database, err := db.Open(filepath.Join(root, "synthetic.db"))
	if err != nil {
		t.Fatalf("open synthetic database: %v", err)
	}
	defer database.Close()

	if _, err := database.ExecContext(context.Background(), `
		INSERT INTO repositories (id, index_url, name, content_type)
		VALUES
			(1, 'local:sideload', 'Local sideloads', 'manga'),
			(2, 'https://example.org/index.min.json', 'Remote repository', 'manga')
	`); err != nil {
		t.Fatalf("insert synthetic repositories: %v", err)
	}

	insertExtension := func(id, repositoryID int64, packageName string, jarPath any, installed, enabled bool) {
		t.Helper()
		_, err := database.ExecContext(context.Background(), `
			INSERT INTO extensions (
				id, repository_id, package_name, name, version, content_type, lang,
				apk_url, jar_path, installed, enabled
			) VALUES (?, ?, ?, ?, '1.0', 'manga', 'en', '', ?, ?, ?)
		`, id, repositoryID, packageName, packageName, jarPath, installed, enabled)
		if err != nil {
			t.Fatalf("insert synthetic extension %s: %v", packageName, err)
		}
	}
	insertExtension(42, 1, "reader.legacy", nil, true, true)
	insertExtension(43, 1, "reader.cached", "/cache/reader-cached.apk", true, true)
	insertExtension(44, 1, "reader.disabled", nil, true, false)
	insertExtension(45, 1, "reader.not-installed", nil, false, true)
	insertExtension(46, 2, "reader.remote-without-jar", nil, true, true)

	storageDir := filepath.Join(root, "sandbox-storage")
	path, mapped, err := createLegacyArtifactRuntimeIDMap(context.Background(), database, storageDir)
	if err != nil {
		t.Fatalf("create legacy artifact runtime map: %v", err)
	}
	if mapped != 1 {
		t.Fatalf("mapped count = %d, want 1", mapped)
	}
	if path == "" {
		t.Fatal("expected a temporary legacy identity map")
	}
	if filepath.Dir(path) != storageDir {
		t.Fatalf("map path %q is not in sandbox storage directory %q", path, storageDir)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read legacy identity map: %v", err)
	}
	if string(got) != "reader.legacy\text-42\n" {
		t.Fatalf("map contents = %q, want only the installed enabled row without JarPath", got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat legacy identity map: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("map permissions = %o, want 600", info.Mode().Perm())
	}
}
