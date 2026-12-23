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
