package graph

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/sandbox"
	syncpkg "tsunagu/backend/internal/sync"
)

func TestInstalledExtensionsDoesNotWaitForSandboxStartup(t *testing.T) {
	dir := t.TempDir()
	conn, err := db.Open(filepath.Join(dir, "installed.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	for _, statement := range []string{
		`INSERT INTO repositories (id, index_url, name) VALUES (1, 'https://example.invalid/index.json', 'Test')`,
		`INSERT INTO extensions (id, repository_id, package_name, name, version, content_type, lang, apk_url, installed)
			VALUES (1, 1, 'eu.kanade.tachiyomi.extension.en.reader', 'Reader', '1.0', 'manga', 'en', 'https://example.invalid/reader.apk', TRUE)`,
	} {
		if _, err := conn.ExecContext(context.Background(), statement); err != nil {
			t.Fatal(err)
		}
	}

	q := sqlcgen.New(conn)
	sy := syncpkg.New(conn, q, dir, dir)
	sc := sandbox.NewSupervised(sandbox.SupervisedConfig{
		Addr: "127.0.0.1:1",
		External: true,
	})
	defer sc.Shutdown()

	resolver := &Resolver{Sy: sy, Sc: sc, Q: q, MediaDir: dir}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	installed, err := resolver.Query().InstalledExtensions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(installed) != 1 || installed[0].Name != "Reader" {
		t.Fatalf("installed extensions = %+v, want the persisted Reader entry", installed)
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("InstalledExtensions waited %s for a sandbox that was not ready", elapsed)
	}
	if sc.ReadyClient() != nil {
		t.Fatal("test unexpectedly started the sandbox")
	}
}
