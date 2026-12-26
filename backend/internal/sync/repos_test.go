package sync

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/repository"
)

func TestArchivedRepositoryKeepsInstalledExtensionOwnership(t *testing.T) {
	dir := t.TempDir()
	conn, err := db.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	q := sqlcgen.New(conn)
	s := New(conn, q, dir, dir)
	ctx := context.Background()
	repoA, err := s.ensureRepository(ctx, "https://a/index.min.json", "A", "manga")
	if err != nil {
		t.Fatal(err)
	}
	repoB, err := s.ensureRepository(ctx, "https://b/index.min.json", "B", "manga")
	if err != nil {
		t.Fatal(err)
	}
	pkg := "eu.kanade.tachiyomi.extension.en.x"
	index := func(apk string) []repository.ParsedExtension {
		return []repository.ParsedExtension{{PackageName: pkg, Name: "X", VersionName: "1", Lang: "en", ApkURL: apk}}
	}

	if err := s.applyRepoIndex(ctx, repoA.ID, index("https://a/x.apk")); err != nil {
		t.Fatal(err)
	}
	if err := s.applyRepoIndex(ctx, repoB.ID, index("https://b/x.apk")); err != nil {
		t.Fatal(err)
	}
	ext, err := q.GetExtensionByPackageName(ctx, pkg)
	if err != nil || ext.RepositoryID != repoA.ID || ext.ApkUrl != "https://a/x.apk" {
		t.Fatalf("mirror overwrote the owning repo's row: %+v %v", ext, err)
	}

	if _, err := conn.Exec(`UPDATE extensions SET installed = TRUE, installed_version = '1' WHERE id = ?`, ext.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRepository(ctx, repoA.ID); err != nil {
		t.Fatal(err)
	}
	ext, err = q.GetExtensionByPackageName(ctx, pkg)
	if err != nil || ext.RepositoryID != repoA.ID || !ext.Installed {
		t.Fatalf("archiving changed installed extension ownership/state: %+v %v", ext, err)
	}

	// A still-active mirror must not silently take over an extension whose source
	// repository was archived. Re-link/reinstall belongs to a later explicit step.
	if err := s.applyRepoIndex(ctx, repoB.ID, index("https://b/updated.apk")); err != nil {
		t.Fatal(err)
	}
	ext, err = q.GetExtensionByPackageName(ctx, pkg)
	if err != nil || ext.RepositoryID != repoA.ID || ext.ApkUrl != "https://a/x.apk" || !ext.Installed {
		t.Fatalf("active mirror silently took over an archived repository's extension: %+v %v", ext, err)
	}
	if active, err := q.ListExtensionsByRepository(ctx, repoA.ID); err != nil || len(active) != 0 {
		t.Fatalf("archived repository still exposed catalog entries: %d, %v", len(active), err)
	}
}

func TestSyncAllRepositoriesFetchesIndexesConcurrentlyAndPreservesOrder(t *testing.T) {
	const repoCount = repositoryIndexConcurrency * 2
	dir := t.TempDir()
	conn, err := db.Open(filepath.Join(dir, "repos.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	started := make(chan struct{}, repoCount)
	release := make(chan struct{})
	var active int32
	var maxActive int32
	indexBody := `[{"name":"Shared Extension","pkg":"eu.kanade.tachiyomi.extension.en.shared","apk":"https://example.com/shared.apk","lang":"en","version":"1.0"}]`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current := atomic.AddInt32(&active, 1)
		for {
			observed := atomic.LoadInt32(&maxActive)
			if current <= observed || atomic.CompareAndSwapInt32(&maxActive, observed, current) {
				break
			}
		}
		started <- struct{}{}
		<-release
		atomic.AddInt32(&active, -1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(indexBody))
	}))
	defer srv.Close()

	q := sqlcgen.New(conn)
	s := New(conn, q, dir, dir)
	ctx := context.Background()
	for i := 0; i < repoCount; i++ {
		url := fmt.Sprintf("%s/repo-%d/index.pb", srv.URL, i)
		if _, err := s.ensureRepository(ctx, url, fmt.Sprintf("Repo %d", i), "manga"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.getOrCreateSideloadRepo(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := q.ListRepositories(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var got []sqlcgen.Repository
	var syncErr error
	done := make(chan struct{})
	go func() {
		got, syncErr = s.SyncAllRepositories(ctx)
		close(done)
	}()

	for i := 0; i < repositoryIndexConcurrency; i++ {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("repository index fetches did not reach the configured concurrency")
		}
	}
	close(release)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("SyncAllRepositories did not finish after index requests were released")
	}
	if syncErr != nil {
		t.Fatalf("SyncAllRepositories returned an error: %v", syncErr)
	}
	if len(got) != len(before) {
		t.Fatalf("returned %d repositories, want %d", len(got), len(before))
	}
	for i := range before {
		if got[i].ID != before[i].ID || got[i].IndexUrl != before[i].IndexUrl {
			t.Fatalf("repository order changed at index %d: got id/url %d/%q, want %d/%q", i, got[i].ID, got[i].IndexUrl, before[i].ID, before[i].IndexUrl)
		}
	}
	if maximum := atomic.LoadInt32(&maxActive); maximum != repositoryIndexConcurrency {
		t.Fatalf("maximum concurrent index requests = %d, want %d", maximum, repositoryIndexConcurrency)
	}

	firstRemoteID := int64(0)
	for _, repo := range got {
		if !strings.HasPrefix(repo.IndexUrl, "local:") {
			firstRemoteID = repo.ID
			break
		}
	}
	owner, err := q.GetExtensionByPackageName(ctx, "eu.kanade.tachiyomi.extension.en.shared")
	if err != nil {
		t.Fatalf("get extension after sync: %v", err)
	}
	if owner.RepositoryID != firstRemoteID {
		t.Fatalf("mirrored package owner = %d, want first repository %d", owner.RepositoryID, firstRemoteID)
	}
}
