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

func TestMirroredPackageKeepsItsRepo(t *testing.T) {
	dir := t.TempDir()
	conn, err := db.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if _, err := conn.Exec(`INSERT INTO repositories (id, index_url) VALUES (1, 'https://a/index.min.json'), (2, 'https://b/index.min.json')`); err != nil {
		t.Fatal(err)
	}
	q := sqlcgen.New(conn)
	s := New(conn, q, dir, dir)
	ctx := context.Background()
	pkg := "eu.kanade.tachiyomi.extension.en.x"
	index := func(apk string) []repository.ParsedExtension {
		return []repository.ParsedExtension{{PackageName: pkg, Name: "X", VersionName: "1", Lang: "en", ApkURL: apk}}
	}

	if err := s.applyRepoIndex(ctx, 1, index("https://a/x.apk")); err != nil {
		t.Fatal(err)
	}
	if err := s.applyRepoIndex(ctx, 2, index("https://b/x.apk")); err != nil {
		t.Fatal(err)
	}
	ext, err := q.GetExtensionByPackageName(ctx, pkg)
	if err != nil || ext.RepositoryID != 1 || ext.ApkUrl != "https://a/x.apk" {
		t.Fatalf("mirror overwrote the owning repo's row: %+v %v", ext, err)
	}

	if _, err := conn.Exec(`UPDATE extensions SET installed = TRUE, installed_version = '1'`); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRepository(ctx, 1); err != nil {
		t.Fatal(err)
	}
	ext, err = q.GetExtensionByPackageName(ctx, pkg)
	if err != nil || !ext.Installed {
		t.Fatalf("installed extension lost with its repo: %+v %v", ext, err)
	}
	// The mirror can now provide updates for it.
	if err := s.applyRepoIndex(ctx, 2, index("https://b/x.apk")); err != nil {
		t.Fatal(err)
	}
	if ext, _ = q.GetExtensionByPackageName(ctx, pkg); ext.RepositoryID != 2 || !ext.Installed {
		t.Fatalf("mirror did not take over: %+v", ext)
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

	for i := 0; i < repoCount; i++ {
		url := fmt.Sprintf("%s/repo-%d/index.pb", srv.URL, i)
		if _, err := conn.Exec(
			"INSERT INTO repositories (id, index_url, name) VALUES (?, ?, ?)",
			i+1, url, fmt.Sprintf("Repo %d", i),
		); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := conn.Exec(
		"INSERT INTO repositories (id, index_url, name) VALUES (?, ?, ?)",
		100, "local:test", "Local",
	); err != nil {
		t.Fatal(err)
	}

	q := sqlcgen.New(conn)
	s := New(conn, q, dir, dir)
	ctx := context.Background()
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
