package graph

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tsunagu/backend/internal/api/graph/model"
	tdb "tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
)

func migrationResolver(t *testing.T, migrate func(ctx context.Context, id int64, ext, external string) (sqlcgen.Medium, error)) *Resolver {
	t.Helper()
	conn, err := tdb.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	for i, title := range []string{"One", "Two", "Three"} {
		if _, err := conn.Exec(`INSERT INTO media (id, external_id, content_type, title) VALUES (?, ?, 'manga', ?)`, i+1, "/old/"+title, title); err != nil {
			t.Fatal(err)
		}
	}
	r := &Resolver{Q: sqlcgen.New(conn), DB: conn}
	r.migrationJobs().migrate = migrate
	return r
}

func waitFinished(t *testing.T, r *Resolver) *model.MigrationJob {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if j := r.migrationJobs().snapshot(); j != nil && !j.Running {
			return j
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("migration never finished")
	return nil
}

func items(n int) []*model.MigrationItemInput {
	var out []*model.MigrationItemInput
	for i := 1; i <= n; i++ {
		out = append(out, &model.MigrationItemInput{MediaID: string(rune('0' + i)), ToExtensionID: "9", ToExternalID: "/new"})
	}
	return out
}

func TestMigrationJobRunsEveryItem(t *testing.T) {
	r := migrationResolver(t, func(ctx context.Context, id int64, ext, external string) (sqlcgen.Medium, error) {
		switch id {
		case 2:
			return sqlcgen.Medium{}, errors.New("source is down")
		case 3:
			return sqlcgen.Medium{}, context.DeadlineExceeded
		}
		return sqlcgen.Medium{ID: 100 + id, ExtensionID: sql.NullInt64{Int64: 9, Valid: true}}, nil
	})
	if _, err := r.startMigration(items(3)); err != nil {
		t.Fatal(err)
	}
	job := waitFinished(t, r)
	if job.Total != 3 || job.Done != 3 || job.Failed != 2 || job.FinishedAt == nil {
		t.Fatalf("job %+v", job)
	}
	one := job.Items[0]
	if one.State != model.MigrationItemStateMigrated || one.NewMediaID == nil || *one.NewMediaID != "101" || one.Title != "One" ||
		one.FromExternalID == nil || *one.FromExternalID != "/old/One" {
		t.Errorf("migrated item %+v", one)
	}
	if job.Items[1].State != model.MigrationItemStateFailed || *job.Items[1].Error != "source is down" {
		t.Errorf("failed item %+v", job.Items[1])
	}
	if e := job.Items[2].Error; e == nil || !strings.Contains(*e, "took longer") {
		t.Errorf("timeout not explained: %v", e)
	}
}

func TestMigrationJobCancelsAndRefusesASecond(t *testing.T) {
	release := make(chan struct{})
	r := migrationResolver(t, func(ctx context.Context, id int64, ext, external string) (sqlcgen.Medium, error) {
		if id == 1 {
			select { // the title in progress when cancel arrives
			case <-release:
			case <-ctx.Done():
				return sqlcgen.Medium{}, ctx.Err()
			}
		}
		return sqlcgen.Medium{ID: 100 + id}, nil
	})
	if _, err := r.startMigration(items(3)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.startMigration(items(1)); !errors.Is(err, errMigrationRunning) {
		t.Fatalf("second migration while one runs: %v", err)
	}
	r.cancelMigration()
	close(release)
	job := waitFinished(t, r)
	if !job.Cancelled {
		t.Error("not marked cancelled")
	}
	for _, it := range job.Items {
		if it.State != model.MigrationItemStateSkipped {
			t.Errorf("item %s = %s, want SKIPPED after cancel", it.MediaID, it.State)
		}
	}
	// Once it's over, a new one may start.
	if _, err := r.startMigration(items(1)); err != nil {
		t.Fatalf("new migration after cancel: %v", err)
	}
	waitFinished(t, r)
}

func TestMigrationJobCancelsOnePendingItemAndContinues(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	r := migrationResolver(t, func(ctx context.Context, id int64, ext, external string) (sqlcgen.Medium, error) {
		if id == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return sqlcgen.Medium{}, ctx.Err()
			}
		}
		return sqlcgen.Medium{ID: 100 + id}, nil
	})
	if _, err := r.startMigration(items(3)); err != nil {
		t.Fatal(err)
	}
	<-started
	partial := r.cancelMigrationItem("2")
	if partial.Items[1].State != model.MigrationItemStateSkipped {
		t.Fatalf("pending item state = %s, want SKIPPED", partial.Items[1].State)
	}
	close(release)
	job := waitFinished(t, r)
	if job.Cancelled || job.Done != 3 || job.Failed != 0 {
		t.Fatalf("job should continue around one skipped title: %+v", job)
	}
	if job.Items[0].State != model.MigrationItemStateMigrated ||
		job.Items[1].State != model.MigrationItemStateSkipped ||
		job.Items[2].State != model.MigrationItemStateMigrated {
		t.Fatalf("unexpected item states: %s, %s, %s", job.Items[0].State, job.Items[1].State, job.Items[2].State)
	}
}

func TestMigrationJobCancelsActiveItemAndContinues(t *testing.T) {
	started := make(chan struct{})
	secondStarted := make(chan struct{})
	continueSecond := make(chan struct{})
	r := migrationResolver(t, func(ctx context.Context, id int64, ext, external string) (sqlcgen.Medium, error) {
		switch id {
		case 1:
			close(started)
			<-ctx.Done()
			return sqlcgen.Medium{}, ctx.Err()
		case 2:
			close(secondStarted)
			<-continueSecond
		}
		return sqlcgen.Medium{ID: 100 + id}, nil
	})
	if _, err := r.startMigration(items(3)); err != nil {
		t.Fatal(err)
	}
	<-started
	partial := r.cancelMigrationItem("1")
	// Hold the following item so the worker cannot finish the whole job before
	// the cancellation snapshot is checked. This tests parent-job continuation
	// without depending on goroutine scheduling.
	<-secondStarted
	if !partial.Running {
		t.Fatal("cancelling one active title must not stop the whole job")
	}
	close(continueSecond)
	job := waitFinished(t, r)
	if job.Cancelled || job.Done != 3 || job.Failed != 0 {
		t.Fatalf("job should continue after active-title cancellation: %+v", job)
	}
	if job.Items[0].State != model.MigrationItemStateSkipped ||
		job.Items[1].State != model.MigrationItemStateMigrated ||
		job.Items[2].State != model.MigrationItemStateMigrated {
		t.Fatalf("unexpected item states: %s, %s, %s", job.Items[0].State, job.Items[1].State, job.Items[2].State)
	}
}

func TestMigrationJobRecoversAfterServerRestartAndResumesOnlyPendingItems(t *testing.T) {
	conn, err := tdb.Open(filepath.Join(t.TempDir(), "resume.db"))
	if err != nil { t.Fatal(err) }
	defer conn.Close()

	now := time.Now()
	newID := "101"
	job := &model.MigrationJob{
		ID: "7", Running: true, Total: 3, Done: 1, StartedAt: now,
		Items: []*model.MigrationItem{
			{MediaID: "1", State: model.MigrationItemStateMigrated, NewMediaID: &newID, ToExtensionID: "9", ToExternalID: "/new"},
			{MediaID: "2", State: model.MigrationItemStateMigrating, ToExtensionID: "9", ToExternalID: "/new"},
			{MediaID: "3", State: model.MigrationItemStatePending, ToExtensionID: "9", ToExternalID: "/new"},
		},
	}
	payload, err := json.Marshal(job)
	if err != nil { t.Fatal(err) }
	if _, err := conn.Exec(`
		INSERT INTO migration_job_state (singleton, payload, interrupted, updated_at)
		VALUES (1, ?, 0, CURRENT_TIMESTAMP)
	`, string(payload)); err != nil { t.Fatal(err) }

	r := &Resolver{Q: sqlcgen.New(conn), DB: conn}
	var calls []int64
	r.migrationJobs().migrate = func(_ context.Context, id int64, _, _ string) (sqlcgen.Medium, error) {
		calls = append(calls, id)
		return sqlcgen.Medium{ID: 200 + id}, nil
	}

	recovered := r.migrationJobs().snapshot()
	if recovered == nil || recovered.Running { t.Fatalf("expected a stopped job after restart, got %+v", recovered) }
	if !hasPendingMigrationItems(recovered) { t.Fatal("recovered job should expose resumable pending work") }
	if recovered.Items[0].State != model.MigrationItemStateMigrated ||
		recovered.Items[1].State != model.MigrationItemStatePending ||
		recovered.Items[2].State != model.MigrationItemStatePending {
		t.Fatalf("recovered item states = %s, %s, %s",
			recovered.Items[0].State, recovered.Items[1].State, recovered.Items[2].State)
	}

	if _, err := r.startMigration(items(3)); err != nil { t.Fatalf("resume recovered job: %v", err) }
	finished := waitFinished(t, r)
	if len(calls) != 2 || calls[0] != 2 || calls[1] != 3 {
		t.Fatalf("resume repeated completed work or skipped pending items: calls %v", calls)
	}
	if finished.Items[0].State != model.MigrationItemStateMigrated ||
		finished.Items[1].State != model.MigrationItemStateMigrated ||
		finished.Items[2].State != model.MigrationItemStateMigrated ||
		finished.Done != 3 || finished.Failed != 0 {
		t.Fatalf("resumed job did not finish cleanly: %+v", finished)
	}

	var persisted string
	var interrupted bool
	if err := conn.QueryRow(`SELECT payload, interrupted FROM migration_job_state WHERE singleton = 1`).Scan(&persisted, &interrupted); err != nil { t.Fatal(err) }
	if interrupted { t.Fatal("completed job should not remain marked interrupted") }
	var stored model.MigrationJob
	if err := json.Unmarshal([]byte(persisted), &stored); err != nil { t.Fatal(err) }
	if stored.Running || stored.Items[2].State != model.MigrationItemStateMigrated {
		t.Fatalf("completed snapshot was not persisted: %+v", stored)
	}
}

func TestMigrationJobRetriesOnlySelectedFailedOrSkippedItems(t *testing.T) {
	var calls []int64
	r := migrationResolver(t, func(_ context.Context, id int64, _, _ string) (sqlcgen.Medium, error) {
		calls = append(calls, id)
		return sqlcgen.Medium{ID: 200 + id, ExtensionID: sql.NullInt64{Int64: 9, Valid: true}}, nil
	})
	now := time.Now()
	finished := now
	migratedID := "101"
	failedMessage := "source timed out"
	skippedMessage := "cancelled individually before migration"
	job := &model.MigrationJob{
		ID: "12", Total: 3, Done: 3, Failed: 1, Cancelled: true, StartedAt: now, FinishedAt: &finished,
		Items: []*model.MigrationItem{
			{MediaID: "1", State: model.MigrationItemStateMigrated, NewMediaID: &migratedID, ToExtensionID: "9", ToExternalID: "/one"},
			{MediaID: "2", State: model.MigrationItemStateFailed, Error: &failedMessage, ToExtensionID: "9", ToExternalID: "/two"},
			{MediaID: "3", State: model.MigrationItemStateSkipped, Error: &skippedMessage, ToExtensionID: "9", ToExternalID: "/three"},
		},
	}
	jobs := r.migrationJobs()
	jobs.mu.Lock()
	jobs.job = job
	jobs.seq = 12
	jobs.mu.Unlock()

	if _, err := r.startMigration([]*model.MigrationItemInput{{MediaID: "2", ToExtensionID: "9", ToExternalID: "/two"}}); err != nil {
		t.Fatalf("retry failed item: %v", err)
	}
	finishedJob := waitFinished(t, r)
	if len(calls) != 1 || calls[0] != 2 {
		t.Fatalf("retry repeated migrated work or touched an unselected item: calls %v", calls)
	}
	if finishedJob.ID != "12" || finishedJob.Total != 3 || finishedJob.Done != 3 || finishedJob.Failed != 0 || finishedJob.Cancelled {
		t.Fatalf("retry should retain the original job and terminal counts: %+v", finishedJob)
	}
	if finishedJob.Items[0].State != model.MigrationItemStateMigrated || finishedJob.Items[0].NewMediaID == nil || *finishedJob.Items[0].NewMediaID != "101" {
		t.Fatalf("already migrated item was changed: %+v", finishedJob.Items[0])
	}
	if finishedJob.Items[1].State != model.MigrationItemStateMigrated || finishedJob.Items[1].NewMediaID == nil || *finishedJob.Items[1].NewMediaID != "202" {
		t.Fatalf("failed item was not retried: %+v", finishedJob.Items[1])
	}
	if finishedJob.Items[2].State != model.MigrationItemStateSkipped {
		t.Fatalf("unselected skipped item must remain untouched: %+v", finishedJob.Items[2])
	}

	if _, err := r.startMigration([]*model.MigrationItemInput{{MediaID: "3", ToExtensionID: "9", ToExternalID: "/three"}}); err != nil {
		t.Fatalf("retry skipped item: %v", err)
	}
	retriedJob := waitFinished(t, r)
	if len(calls) != 2 || calls[0] != 2 || calls[1] != 3 {
		t.Fatalf("retrying skipped work repeated an already migrated title: calls %v", calls)
	}
	if retriedJob.ID != "12" || retriedJob.Total != 3 || retriedJob.Done != 3 || retriedJob.Failed != 0 {
		t.Fatalf("retrying SKIPPED should retain the same complete batch: %+v", retriedJob)
	}
	if retriedJob.Items[0].NewMediaID == nil || *retriedJob.Items[0].NewMediaID != "101" ||
		retriedJob.Items[1].NewMediaID == nil || *retriedJob.Items[1].NewMediaID != "202" ||
		retriedJob.Items[2].NewMediaID == nil || *retriedJob.Items[2].NewMediaID != "203" {
		t.Fatalf("retrying SKIPPED must retain prior migrations and complete only the selected item: %+v", retriedJob.Items)
	}
}

func TestInterruptedMigrationRejectsChangedDestination(t *testing.T) {
	conn, err := tdb.Open(filepath.Join(t.TempDir(), "resume-mismatch.db"))
	if err != nil { t.Fatal(err) }
	defer conn.Close()

	job := &model.MigrationJob{
		ID: "8", Running: true, Total: 1, StartedAt: time.Now(),
		Items: []*model.MigrationItem{
			{MediaID: "1", State: model.MigrationItemStatePending, ToExtensionID: "9", ToExternalID: "/reviewed"},
		},
	}
	payload, err := json.Marshal(job)
	if err != nil { t.Fatal(err) }
	if _, err := conn.Exec(`
		INSERT INTO migration_job_state (singleton, payload, interrupted, updated_at)
		VALUES (1, ?, 0, CURRENT_TIMESTAMP)
	`, string(payload)); err != nil { t.Fatal(err) }

	r := &Resolver{Q: sqlcgen.New(conn), DB: conn}
	changed := []*model.MigrationItemInput{{MediaID: "1", ToExtensionID: "9", ToExternalID: "/different"}}
	if _, err := r.startMigration(changed); !errors.Is(err, errMigrationResumeMismatch) {
		t.Fatalf("changed destination should be rejected, got %v", err)
	}
	jobAfter := r.migrationJobs().snapshot()
	if jobAfter == nil || jobAfter.Items[0].ToExternalID != "/reviewed" {
		t.Fatalf("stored destination was changed: %+v", jobAfter)
	}
}

func TestResolveExtensionByIDDisambiguatesSharedPackageNames(t *testing.T) {
	ctx := context.Background()
	conn, err := tdb.OpenRaw(filepath.Join(t.TempDir(), "extensions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	if _, err := conn.Exec(`CREATE TABLE repositories (
		id INTEGER PRIMARY KEY,
		index_url TEXT NOT NULL,
		repository_key TEXT NOT NULL UNIQUE
	)`); err != nil {
		t.Fatalf("create repositories schema: %v", err)
	}
	for _, repo := range []struct {
		id  int64
		url string
		key string
	}{
		{id: 1, url: "https://repo-a.example/index.json", key: "repo-a"},
		{id: 2, url: "https://repo-b.example/index.json", key: "repo-b"},
	} {
		if _, err := conn.ExecContext(ctx,
			"INSERT INTO repositories (id, index_url, repository_key) VALUES (?, ?, ?)",
			repo.id, repo.url, repo.key,
		); err != nil {
			t.Fatalf("insert repository %s: %v", repo.key, err)
		}
	}
	if _, err := conn.Exec(`CREATE TABLE extensions (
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
		needs_update BOOLEAN NOT NULL DEFAULT FALSE,
		is_nsfw BOOLEAN NOT NULL DEFAULT FALSE,
		supports_latest BOOLEAN NOT NULL DEFAULT TRUE,
		source_id INTEGER NOT NULL DEFAULT 0,
		base_url TEXT NOT NULL DEFAULT '',
		UNIQUE(repository_id, package_name)
	)`); err != nil {
		t.Fatalf("create repository-scoped extension schema: %v", err)
	}
	for _, ext := range []struct {
		id           int64
		repositoryID int64
		name         string
	}{
		{id: 10, repositoryID: 1, name: "Reader A"},
		{id: 20, repositoryID: 2, name: "Reader B"},
	} {
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO extensions (id, repository_id, package_name, name, version, content_type, lang)
			VALUES (?, ?, 'org.example.shared', ?, '1.0', 'manga', 'en')
		`, ext.id, ext.repositoryID, ext.name); err != nil {
			t.Fatalf("insert %s: %v", ext.name, err)
		}
	}
	if _, err := conn.Exec(`CREATE TABLE extension_source_variants (
		repository_key TEXT,
		package_name TEXT NOT NULL,
		source_id INTEGER NOT NULL,
		extension_id INTEGER,
		name TEXT NOT NULL,
		lang TEXT NOT NULL,
		icon_url TEXT,
		content_type TEXT NOT NULL,
		supports_latest BOOLEAN NOT NULL,
		base_url TEXT NOT NULL,
		is_preferred BOOLEAN NOT NULL DEFAULT FALSE,
		available BOOLEAN NOT NULL DEFAULT TRUE,
		PRIMARY KEY(repository_key, package_name, source_id)
	)`); err != nil {
		t.Fatalf("create repository-scoped source variants schema: %v", err)
	}
	for _, variant := range []struct {
		repositoryKey string
		extensionID   int64
		name          string
		lang          string
		supportsLatest bool
		baseURL       string
	}{
		{repositoryKey: "repo-a", extensionID: 10, name: "Reader A Portuguese", lang: "pt-BR", supportsLatest: true, baseURL: "https://repo-a.example/pt"},
		{repositoryKey: "repo-b", extensionID: 20, name: "Reader B English", lang: "en", supportsLatest: false, baseURL: "https://repo-b.example/en"},
	} {
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO extension_source_variants
				(repository_key, package_name, source_id, extension_id, name, lang, content_type, supports_latest, base_url)
			VALUES (?, 'org.example.shared', 777, ?, ?, ?, 'manga', ?, ?)
		`, variant.repositoryKey, variant.extensionID, variant.name, variant.lang, variant.supportsLatest, variant.baseURL); err != nil {
			t.Fatalf("insert %s source variant: %v", variant.name, err)
		}
	}

	r := &Resolver{Q: sqlcgen.New(conn), DB: conn}
	for _, want := range []struct {
		id   string
		row  int64
		name string
	}{
		{id: "10", row: 10, name: "Reader A"},
		{id: "20", row: 20, name: "Reader B"},
	} {
		got, err := r.resolveExtension(ctx, want.id)
		if err != nil {
			t.Fatalf("resolve local extension ID %s: %v", want.id, err)
		}
		if got.ID != want.row || got.Name != want.name {
			t.Fatalf("resolve %s = row %d (%s), want row %d (%s)", want.id, got.ID, got.Name, want.row, want.name)
		}
	}
	for _, want := range []struct {
		id             string
		row            int64
		name           string
		lang           string
		supportsLatest bool
		baseURL        string
	}{
		{id: "10@777", row: 10, name: "Reader A", lang: "pt-BR", supportsLatest: true, baseURL: "https://repo-a.example/pt"},
		{id: "20@777", row: 20, name: "Reader B", lang: "en", supportsLatest: false, baseURL: "https://repo-b.example/en"},
	} {
		got, err := r.resolveExtension(ctx, want.id)
		if err != nil {
			t.Fatalf("resolve source variant %s: %v", want.id, err)
		}
		if got.ID != want.row || got.Name != want.name || got.SourceID != 777 ||
			got.Lang != want.lang || got.SupportsLatest != want.supportsLatest || got.BaseUrl != want.baseURL {
			t.Errorf("resolve source variant %s = %+v", want.id, got)
		}
	}
	if _, err := r.resolveExtension(ctx, "org.example.shared"); err == nil {
		t.Fatal("ambiguous legacy package-name lookup selected an arbitrary repository")
	}
}
