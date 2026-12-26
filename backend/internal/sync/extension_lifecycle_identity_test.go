package sync

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/repository"
)

func TestExtensionLifecycleByIDTouchesOnlySelectedLocalRow(t *testing.T) {
	var secondVersionRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/reader-a.apk":
			_, _ = w.Write([]byte("reader-a"))
		case "/reader-b-v1.apk":
			_, _ = w.Write([]byte("reader-b-v1"))
		case "/reader-b-v2.apk":
			secondVersionRequests++
			_, _ = w.Write([]byte("reader-b-v2"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	root := t.TempDir()
	conn, err := db.Open(filepath.Join(root, "extensions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ctx := context.Background()
	repoURL := "https://example.invalid/index.json"
	repoKey, err := repository.RepositoryIdentityKey(repoURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO repositories (id, index_url, name, repository_key) VALUES (1, ?, 'Test', ?)",
		repoURL, repoKey,
	); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		id     int64
		pkg    string
		name   string
		apkURL string
	}{
		{1, "eu.example.reader.a", "Reader A", server.URL + "/reader-a.apk"},
		{2, "eu.example.reader.b", "Reader B", server.URL + "/reader-b-v1.apk"},
	} {
		_, err := conn.ExecContext(ctx,
			"INSERT INTO extensions (id, repository_id, package_name, name, version, content_type, lang, apk_url) VALUES (?, 1, ?, ?, '1.0', 'manga', 'en', ?)",
			row.id, row.pkg, row.name, row.apkURL,
		)
		if err != nil {
			t.Fatal(err)
		}
	}

	q := sqlcgen.New(conn)
	cache := filepath.Join(root, "cache")
	s := New(conn, q, cache, filepath.Join(root, "media"))

	installed, err := s.InstallExtensionByID(ctx, 2)
	if err != nil {
		t.Fatalf("InstallExtensionByID(2): %v", err)
	}
	if !installed.Installed || !installed.JarPath.Valid {
		t.Fatalf("target extension was not installed: %+v", installed)
	}
	if got, want := filepath.Base(installed.JarPath.String), "ext-2-1.0.apk"; got != want {
		t.Fatalf("artifact filename = %q, want %q", got, want)
	}

	untouched, err := q.GetExtension(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if untouched.Installed || untouched.JarPath.Valid {
		t.Fatalf("installing row 2 changed row 1: %+v", untouched)
	}

	if _, err := conn.ExecContext(ctx,
		"UPDATE extensions SET version = '2.0', apk_url = ? WHERE id = 2",
		server.URL+"/reader-b-v2.apk",
	); err != nil {
		t.Fatal(err)
	}
	updated, err := s.UpdateExtensionByID(ctx, 2)
	if err != nil {
		t.Fatalf("UpdateExtensionByID(2): %v", err)
	}
	if !updated.InstalledVersion.Valid || updated.InstalledVersion.String != "2.0" || !updated.JarPath.Valid {
		t.Fatalf("target extension did not update: %+v", updated)
	}
	if got, want := filepath.Base(updated.JarPath.String), "ext-2-2.0.apk"; got != want {
		t.Fatalf("updated artifact filename = %q, want %q", got, want)
	}
	if secondVersionRequests != 1 {
		t.Fatalf("downloaded target version %d times, want once", secondVersionRequests)
	}
	if _, err := os.Stat(installed.JarPath.String); !os.IsNotExist(err) {
		t.Fatalf("old artifact should be removed after successful update; stat error = %v", err)
	}

	uninstalled, err := s.UninstallExtensionByID(ctx, 2)
	if err != nil {
		t.Fatalf("UninstallExtensionByID(2): %v", err)
	}
	if uninstalled.Installed || uninstalled.JarPath.Valid {
		t.Fatalf("target extension remains installed: %+v", uninstalled)
	}
	if _, err := os.Stat(updated.JarPath.String); !os.IsNotExist(err) {
		t.Fatalf("target artifact should be removed by uninstall; stat error = %v", err)
	}

	stillUntouched, err := q.GetExtension(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if stillUntouched.Installed || stillUntouched.JarPath.Valid {
		t.Fatalf("uninstalling row 2 changed row 1: %+v", stillUntouched)
	}
	if got := fmt.Sprintf("ext-%d", uninstalled.ID); got != "ext-2" {
		t.Fatalf("runtime identity = %q, want ext-2", got)
	}
}


func TestExtensionLifecycleUsesPersistedRuntimeIDWhenAvailable(t *testing.T) {
	const persisted = "8b24a6af-3d2e-4a43-8d2d-28f9b9b2edaa"
	var secondVersionRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/reader-v1.apk": _, _ = w.Write([]byte("reader-v1"))
		case "/reader-v2.apk": secondVersionRequests++; _, _ = w.Write([]byte("reader-v2"))
		default: http.NotFound(w, r)
		}
	}))
	defer server.Close()
	root := t.TempDir()
	conn, err := db.Open(filepath.Join(root, "extensions-runtime.db"))
	if err != nil { t.Fatal(err) }
	t.Cleanup(func() { _ = conn.Close() })
	ctx := context.Background()
	repoURL := "https://runtime.example/index.json"
	repoKey, err := repository.RepositoryIdentityKey(repoURL)
	if err != nil { t.Fatal(err) }
	if _, err := conn.ExecContext(ctx, "INSERT INTO repositories (id, index_url, name, repository_key) VALUES (1, ?, 'Runtime IDs', ?)", repoURL, repoKey); err != nil { t.Fatal(err) }
	if _, err := conn.ExecContext(ctx, "ALTER TABLE extensions ADD COLUMN runtime_id TEXT"); err != nil { t.Fatalf("add runtime_id column: %v", err) }
	if _, err := conn.ExecContext(ctx, "CREATE UNIQUE INDEX idx_extensions_runtime_id_test ON extensions(runtime_id)"); err != nil { t.Fatalf("add runtime_id unique index: %v", err) }
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO extensions (repository_id, package_name, name, version, content_type, lang, apk_url, runtime_id)
		VALUES (1, 'eu.example.reader', 'Reader', '1.0', 'manga', 'en', ?, ?)
	`, server.URL+"/reader-v1.apk", persisted); err != nil { t.Fatalf("insert runtime extension: %v", err) }

	q := sqlcgen.New(conn)
	ext, err := q.GetExtension(ctx, 1)
	if err != nil { t.Fatalf("get hydrated runtime extension: %v", err) }
	if ext.RuntimeID != persisted { t.Fatalf("hydrated runtime ID = %q, want %q", ext.RuntimeID, persisted) }
	s := New(conn, q, filepath.Join(root, "cache"), filepath.Join(root, "media"))
	installed, err := s.InstallExtensionByID(ctx, ext.ID)
	if err != nil { t.Fatalf("install runtime extension: %v", err) }
	if installed.RuntimeID != persisted { t.Fatalf("install changed runtime ID: %q", installed.RuntimeID) }
	if got, want := filepath.Base(installed.JarPath.String), persisted+"-1.0.apk"; got != want { t.Fatalf("runtime artifact filename = %q, want %q", got, want) }

	if _, err := conn.ExecContext(ctx, "UPDATE extensions SET version = '2.0', apk_url = ? WHERE id = 1", server.URL+"/reader-v2.apk"); err != nil { t.Fatal(err) }
	updated, err := s.UpdateExtensionByID(ctx, 1)
	if err != nil { t.Fatalf("update runtime extension: %v", err) }
	if updated.RuntimeID != persisted { t.Fatalf("update changed runtime ID: %q", updated.RuntimeID) }
	if got, want := filepath.Base(updated.JarPath.String), persisted+"-2.0.apk"; got != want { t.Fatalf("updated artifact filename = %q, want %q", got, want) }
	if secondVersionRequests != 1 { t.Fatalf("second version downloaded %d times, want 1", secondVersionRequests) }

	uninstalled, err := s.UninstallExtensionByID(ctx, 1)
	if err != nil { t.Fatalf("uninstall runtime extension: %v", err) }
	if uninstalled.RuntimeID != persisted { t.Fatalf("uninstall lost runtime ID: %q", uninstalled.RuntimeID) }
	if _, err := os.Stat(updated.JarPath.String); !os.IsNotExist(err) { t.Fatalf("persisted-ID artifact should be removed; stat error=%v", err) }
}
