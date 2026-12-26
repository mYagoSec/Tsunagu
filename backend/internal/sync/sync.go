package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"tsunagu/backend/internal/anilistrl"
	"tsunagu/backend/internal/chapternum"
	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/image"
	"tsunagu/backend/internal/outbound"
	"tsunagu/backend/internal/repository"
	"tsunagu/backend/internal/sandbox"
	sandboxv1 "tsunagu/backend/internal/sandbox/gen/sandbox/v1"
	"tsunagu/backend/internal/titlematch"
	"tsunagu/backend/internal/titles"
)

type Syncer struct {
	db       *sql.DB
	q        *sqlcgen.Queries
	titles   *titles.Store
	cacheDir string
	mediaDir string

	installMu       sync.Mutex
	repositoryAddMu sync.Mutex
	locks     map[string]*sync.Mutex // one per local extension row
	fetches   singleflight.Group
	// chapterFetches coalesces the background ensure started by Media with an
	// explicit foreground SyncChapters mutation for the same media.
	chapterFetches singleflight.Group

	updateMu   sync.Mutex
	updateProg LibraryUpdateProgress

	enricher  Enricher
	recompute Recomputer

	onChecked  func(ctx context.Context, mediaID int64, newChapterIDs []int64)
	onFinished func(ctx context.Context)

	preferAPK bool
}

type Enricher interface {
	AutoEnrich(ctx context.Context, mediaID int64) error
}

type Recomputer interface {
	RecomputeMedia(ctx context.Context, mediaID int64) error
}

func (s *Syncer) SetEnricher(e Enricher)     { s.enricher = e }
func (s *Syncer) SetRecomputer(r Recomputer) { s.recompute = r }

func (s *Syncer) SetPreferAPK(v bool) { s.preferAPK = v }

// SetLibraryUpdateHooks registers callbacks for library update progress.
func (s *Syncer) SetLibraryUpdateHooks(
	onChecked func(ctx context.Context, mediaID int64, newChapterIDs []int64),
	onFinished func(ctx context.Context),
) {
	s.onChecked = onChecked
	s.onFinished = onFinished
}

func New(db *sql.DB, q *sqlcgen.Queries, cacheDir, mediaDir string) *Syncer {
	return &Syncer{db: db, q: q, titles: titles.New(db), cacheDir: cacheDir, mediaDir: mediaDir, locks: make(map[string]*sync.Mutex)}
}

var ErrAmbiguousExtensionPackageName = errors.New("extension package name matches multiple repositories; use extension ID")

// uniqueExtensionIDForPackageName is deliberately strict: packageName is APK metadata,
// not a globally unique extension identity once repositories can publish duplicates.
func uniqueExtensionIDForPackageName(packageName string, ids []int64) (int64, error) {
	switch len(ids) {
	case 0:
		return 0, sql.ErrNoRows
	case 1:
		if ids[0] <= 0 {
			return 0, fmt.Errorf("extension package %q returned invalid local ID %d", packageName, ids[0])
		}
		return ids[0], nil
	default:
		return 0, fmt.Errorf("%w: %q", ErrAmbiguousExtensionPackageName, packageName)
	}
}

// GetExtensionByPackageName is a legacy compatibility lookup. It succeeds only
// when the package identifies exactly one local extension row. New callers should
// address extensions by ID so duplicate package names across repositories remain safe.
// ResolveUniqueExtensionByPackageName is the shared, ambiguity-safe compatibility
// lookup for APIs that still accept packageName. New callers should use the local
// extension ID. A single bounded SELECT returns enough row data to resolve a unique
// match without opening a write-locking transaction on the SQLite desktop connection.
func ResolveUniqueExtensionByPackageName(ctx context.Context, database *sql.DB, queries *sqlcgen.Queries, packageName string) (sqlcgen.Extension, error) {
	if database == nil || queries == nil {
		return sqlcgen.Extension{}, errors.New("extension package lookup requires a database and query set")
	}

	matches, err := queries.GetExtensionsByPackageName(ctx, packageName)
	if err != nil {
		return sqlcgen.Extension{}, fmt.Errorf("find extension package %q: %w", packageName, err)
	}
	ids := make([]int64, len(matches))
	for i := range matches {
		ids[i] = matches[i].ID
	}
	if _, err := uniqueExtensionIDForPackageName(packageName, ids); err != nil {
		return sqlcgen.Extension{}, err
	}
	return matches[0], nil
}

// GetExtensionByPackageName preserves the legacy Syncer API while refusing
// to choose an arbitrary owner once two repositories expose the same package.
func (s *Syncer) GetExtensionByPackageName(ctx context.Context, packageName string) (sqlcgen.Extension, error) {
	return ResolveUniqueExtensionByPackageName(ctx, s.db, s.q, packageName)
}

type LibraryUpdateProgress struct {
	Running      bool
	Total        int
	Done         int
	CurrentTitle string
	NewChapters  int
	FailedTitles []string
	StartedAt    time.Time
	FinishedAt   time.Time
}

func (s *Syncer) LibraryUpdateStatus() LibraryUpdateProgress {
	s.updateMu.Lock()
	defer s.updateMu.Unlock()
	p := s.updateProg
	p.FailedTitles = append([]string(nil), s.updateProg.FailedTitles...)
	return p
}

func (s *Syncer) LibraryUpdateTargets(ctx context.Context, folderID *int64) ([]int64, error) {
	if folderID == nil {
		return s.q.ListUpdateTargetMediaIDs(ctx)
	}
	rows, err := s.q.ListMediaInFolder(ctx, *folderID)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(rows))
	for _, m := range rows {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

func (s *Syncer) StartLibraryUpdate(sc *sandbox.SupervisedClient, ids []int64) bool {
	s.updateMu.Lock()
	if s.updateProg.Running {
		s.updateMu.Unlock()
		return false
	}

	s.updateProg = LibraryUpdateProgress{
		Running:   true,
		Total:     len(ids),
		StartedAt: time.Now(),
	}
	s.updateMu.Unlock()

	go s.runLibraryUpdate(sc, ids)
	return true
}

func (s *Syncer) runLibraryUpdate(sc *sandbox.SupervisedClient, ids []int64) {
	ctx := context.Background()
	defer func() {
		s.updateMu.Lock()
		s.updateProg.Running = false
		s.updateProg.CurrentTitle = ""
		s.updateProg.FinishedAt = time.Now()
		s.updateMu.Unlock()
		if s.onFinished != nil {
			s.onFinished(ctx)
		}
	}()

	release := sc.Hold()
	defer release()

	if _, err := sc.Ensure(ctx); err != nil {
		s.updateMu.Lock()
		s.updateProg.FailedTitles = append(s.updateProg.FailedTitles, "sandbox unavailable: "+err.Error())
		s.updateMu.Unlock()
		return
	}

	for _, id := range ids {
		m, err := s.q.GetMedia(ctx, id)
		if err != nil {
			continue
		}

		s.updateMu.Lock()
		s.updateProg.CurrentTitle = m.Title
		s.updateMu.Unlock()

		before, _ := s.q.ListChaptersByMedia(ctx, id)

		var after []sqlcgen.Chapter
		c, err := sc.Ensure(ctx)
		if err == nil {
			after, err = s.SyncChapters(ctx, c, id)
		}
		if err != nil {
			s.updateMu.Lock()
			s.updateProg.FailedTitles = append(s.updateProg.FailedTitles, m.Title)
			s.updateProg.Done++
			s.updateMu.Unlock()
			// A failing source waits for its interval too.
			if s.onChecked != nil {
				s.onChecked(ctx, id, nil)
			}
			continue
		}
		newIDs := newChapterIDs(before, after)
		if s.onChecked != nil {
			s.onChecked(ctx, id, newIDs)
		}

		s.updateMu.Lock()
		s.updateProg.NewChapters += len(newIDs)
		s.updateProg.Done++
		s.updateMu.Unlock()
	}
}

func newChapterIDs(before, after []sqlcgen.Chapter) []int64 {
	if len(before) == 0 {
		return nil
	}
	fresh, stale := diffChapters(before, after)
	replaced := make(map[int64]bool)
	match := chapterMatcher(fresh)
	for _, old := range stale {
		if ch, ok := match(old); ok {
			replaced[ch.ID] = true
		}
	}
	var ids []int64
	for _, ch := range fresh {
		if !replaced[ch.ID] {
			ids = append(ids, ch.ID)
		}
	}
	return ids
}

// diffChapters returns newly listed chapters and known ones no longer listed.
func diffChapters(before, after []sqlcgen.Chapter) (fresh, stale []sqlcgen.Chapter) {
	known := make(map[string]bool, len(before))
	for _, ch := range before {
		known[ch.ExternalID] = true
	}
	listed := make(map[string]bool, len(after))
	for _, ch := range after {
		listed[ch.ExternalID] = true
		if !known[ch.ExternalID] {
			fresh = append(fresh, ch)
		}
	}
	for _, ch := range before {
		if !listed[ch.ExternalID] {
			stale = append(stale, ch)
		}
	}
	return fresh, stale
}

// pruneStaleChapters moves state from replaced chapters and drops the rest unless downloaded.
func pruneStaleChapters(ctx context.Context, q *sqlcgen.Queries, before, after []sqlcgen.Chapter) error {
	fresh, stale := diffChapters(before, after)
	// Far fewer chapters means the source is more likely failing.
	partial := len(after) < len(before)/2
	match := chapterMatcher(fresh)
	for _, old := range stale {
		if repl, ok := match(old); ok {
			if err := moveChapterState(ctx, q, old.ID, repl.ID); err != nil {
				return fmt.Errorf("move chapter %d to %d: %w", old.ID, repl.ID, err)
			}
		} else if partial {
			continue
		} else if has, err := q.ChapterHasDownload(ctx, old.ID); err != nil {
			return err
		} else if has {
			continue
		}
		if err := q.DeleteChapter(ctx, old.ID); err != nil {
			return fmt.Errorf("delete stale chapter %d: %w", old.ID, err)
		}
	}
	return nil
}

func moveChapterState(ctx context.Context, q *sqlcgen.Queries, from, to int64) error {
	if err := q.MoveChapterProgress(ctx, sqlcgen.MoveChapterProgressParams{FromID: from, ToID: to}); err != nil {
		return err
	}
	if err := q.MoveChapterBookmark(ctx, sqlcgen.MoveChapterBookmarkParams{FromID: from, ToID: to}); err != nil {
		return err
	}
	if err := q.MoveChapterDownloads(ctx, sqlcgen.MoveChapterDownloadsParams{FromID: from, ToID: to}); err != nil {
		return err
	}
	if err := q.MoveChapterPages(ctx, sqlcgen.MoveChapterPagesParams{FromID: from, ToID: to}); err != nil {
		return err
	}
	if err := q.MoveChapterNovelContent(ctx, sqlcgen.MoveChapterNovelContentParams{FromID: from, ToID: to}); err != nil {
		return err
	}
	return q.MoveChapterEpisodeStream(ctx, sqlcgen.MoveChapterEpisodeStreamParams{FromID: from, ToID: to})
}

func (s *Syncer) lockFor(packageName string) *sync.Mutex {
	s.installMu.Lock()
	defer s.installMu.Unlock()
	l, ok := s.locks[packageName]
	if !ok {
		l = &sync.Mutex{}
		s.locks[packageName] = l
	}
	return l
}

// ensureRepository creates or reactivates a repository by its stable identity.
// It serializes check/create/archive transitions and never moves extension ownership.
func (s *Syncer) ensureRepository(ctx context.Context, indexURL, name, contentType string) (sqlcgen.Repository, error) {
	key := repository.SideloadRepositoryKey
	if indexURL != sideloadRepoURL {
		var err error
		key, err = repository.RepositoryIdentityKey(indexURL)
		if err != nil {
			return sqlcgen.Repository{}, fmt.Errorf("canonicalize repository URL: %w", err)
		}
	}
	if name == "" {
		if indexURL == sideloadRepoURL {
			name = "Sideloaded"
		} else {
			name = repository.DeriveRepoName(indexURL)
		}
	}
	if contentType == "" {
		contentType = "manga"
	}

	s.repositoryAddMu.Lock()
	defer s.repositoryAddMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return sqlcgen.Repository{}, fmt.Errorf("begin repository identity transaction: %w", err)
	}
	defer tx.Rollback()

	var repo sqlcgen.Repository
	err = tx.QueryRowContext(ctx, `
		SELECT id, index_url, name, content_type, added_at, last_synced_at
		FROM repositories
		WHERE repository_key = ?
	`, key).Scan(&repo.ID, &repo.IndexUrl, &repo.Name, &repo.ContentType, &repo.AddedAt, &repo.LastSyncedAt)
	switch {
	case err == nil:
		// Userinfo is intentionally excluded from identity, so refresh the stored
		// URL to retain updated credentials while preserving the same repository key.
		if _, err := tx.ExecContext(ctx, `
			UPDATE repositories
			SET index_url = ?, content_type = ?, archived_at = NULL
			WHERE id = ?
		`, indexURL, contentType, repo.ID); err != nil {
			return sqlcgen.Repository{}, fmt.Errorf("reactivate repository %d: %w", repo.ID, err)
		}
		repo.IndexUrl = indexURL
		repo.ContentType = contentType
	case errors.Is(err, sql.ErrNoRows):
		err = tx.QueryRowContext(ctx, `
			INSERT INTO repositories (index_url, name, content_type, repository_key)
			VALUES (?, ?, ?, ?)
			RETURNING id, index_url, name, content_type, added_at, last_synced_at
		`, indexURL, nullString(name), contentType, key).Scan(
			&repo.ID, &repo.IndexUrl, &repo.Name, &repo.ContentType, &repo.AddedAt, &repo.LastSyncedAt,
		)
		if err != nil {
			return sqlcgen.Repository{}, fmt.Errorf("create repository with stable identity: %w", err)
		}
	default:
		return sqlcgen.Repository{}, fmt.Errorf("find repository by stable identity: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return sqlcgen.Repository{}, fmt.Errorf("commit repository identity transaction: %w", err)
	}
	return repo, nil
}

func (s *Syncer) AddRepository(ctx context.Context, indexURL string, name string) (sqlcgen.Repository, error) {
	if _, err := repository.RepositoryIdentityKey(indexURL); err != nil {
		return sqlcgen.Repository{}, fmt.Errorf("invalid repository URL: %w", err)
	}
	parsed, err := repository.FetchIndex(indexURL)
	if err != nil {
		return sqlcgen.Repository{}, err
	}

	repoContentType := "manga"
	if len(parsed) > 0 {
		if parsed[0].ContentType != "" {
			repoContentType = parsed[0].ContentType
		} else {
			repoContentType = repository.ClassifyContentType(parsed[0].PackageName)
		}
	}
	if name == "" {
		name = repository.DeriveRepoName(indexURL)
	}

	repo, err := s.ensureRepository(ctx, indexURL, name, repoContentType)
	if err != nil {
		return sqlcgen.Repository{}, err
	}
	return s.syncFetchedRepository(ctx, repo, parsed)
}

var ErrRepositoryArchived = errors.New("repository is archived")

func (s *Syncer) applyRepoIndex(ctx context.Context, repoID int64, parsed []repository.ParsedExtension) error {
	return s.applyRepoIndexForSnapshot(ctx, repoID, "", parsed)
}

// applyRepoIndexForSnapshot serializes the active-state/URL check and all index writes
// with archive/re-add. expectedURL is supplied by a completed network fetch; an empty
// value is reserved for direct callers that already own the repository identity.
func (s *Syncer) applyRepoIndexForSnapshot(ctx context.Context, repoID int64, expectedURL string, parsed []repository.ParsedExtension) error {
	s.repositoryAddMu.Lock()
	defer s.repositoryAddMu.Unlock()

	active, err := s.q.GetRepository(ctx, repoID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: repository %d", ErrRepositoryArchived, repoID)
		}
		return fmt.Errorf("check repository %d before applying index: %w", repoID, err)
	}
	if expectedURL != "" && active.IndexUrl != expectedURL {
		return fmt.Errorf("repository %d index URL changed while the index was being fetched; skip stale result", repoID)
	}

	started := time.Now()
	var upsertTotal, upsertMax, touchDuration time.Duration
	slowUpserts := 0
	status := "success"
	defer func() {
		total := time.Since(started)
		if status != "success" || total >= 100*time.Millisecond ||
			upsertMax >= 50*time.Millisecond || touchDuration >= 50*time.Millisecond {
			log.Printf("repository_apply_perf repo_id=%d extensions=%d status=%s upsert_total_ms=%d upsert_max_ms=%d slow_upserts=%d touch_ms=%d total_ms=%d",
				repoID, len(parsed), status, upsertTotal.Milliseconds(), upsertMax.Milliseconds(),
				slowUpserts, touchDuration.Milliseconds(), total.Milliseconds())
		}
	}()

	for _, ext := range parsed {
		contentType := ext.ContentType
		if contentType == "" {
			contentType = repository.ClassifyContentType(ext.PackageName)
		}
		upsertStarted := time.Now()
		_, err := s.q.UpsertExtension(ctx, sqlcgen.UpsertExtensionParams{
			RepositoryID: repoID,
			PackageName:  ext.PackageName,
			Name:         ext.Name,
			Version:      ext.VersionName,
			ContentType:  contentType,
			Lang:         strings.ToLower(strings.TrimSpace(ext.Lang)),
			IconUrl:      nullString(ext.IconURL),
			ApkUrl:       ext.ApkURL,
			JarUrl:       nullString(ext.JarURL),
			IsNsfw:       ext.IsNsfw,
		})
		elapsed := time.Since(upsertStarted)
		upsertTotal += elapsed
		if elapsed > upsertMax {
			upsertMax = elapsed
		}
		if elapsed >= 100*time.Millisecond {
			slowUpserts++
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) { // ErrNoRows: another repo owns this package
			status = "upsert_error"
			return fmt.Errorf("upsert extension %s: %w", ext.PackageName, err)
		}
	}
	touchStarted := time.Now()
	if err := s.q.TouchRepositorySync(ctx, repoID); err != nil {
		touchDuration = time.Since(touchStarted)
		status = "touch_error"
		return fmt.Errorf("touch repository sync: %w", err)
	}
	touchDuration = time.Since(touchStarted)
	return nil
}

func (s *Syncer) ListRepositories(ctx context.Context) ([]sqlcgen.Repository, error) {
	return s.q.ListRepositories(ctx)
}

const repositoryIndexConcurrency = 4

type repositoryIndexFetch struct {
	extensions []repository.ParsedExtension
	err        error
}

func logRepositorySyncPerf(stage string, startedAt time.Time, count, failures int, status string) {
	log.Printf(
		"repository_sync_perf stage=%s duration_ms=%d count=%d failures=%d status=%s concurrency=%d",
		stage, time.Since(startedAt).Milliseconds(), count, failures, status, repositoryIndexConcurrency,
	)
}

func (s *Syncer) syncFetchedRepository(ctx context.Context, repo sqlcgen.Repository, parsed []repository.ParsedExtension) (sqlcgen.Repository, error) {
	if err := s.applyRepoIndexForSnapshot(ctx, repo.ID, repo.IndexUrl, parsed); err != nil {
		return sqlcgen.Repository{}, err
	}
	return s.q.GetRepository(ctx, repo.ID)
}

func (s *Syncer) SyncRepository(ctx context.Context, id int64) (sqlcgen.Repository, error) {
	repo, err := s.q.GetRepository(ctx, id)
	if err != nil {
		return sqlcgen.Repository{}, fmt.Errorf("get repository %d: %w", id, err)
	}
	if strings.HasPrefix(repo.IndexUrl, "local:") {
		return repo, nil
	}
	parsed, err := repository.FetchIndexContext(ctx, repo.IndexUrl)
	if err != nil {
		return sqlcgen.Repository{}, err
	}
	return s.syncFetchedRepository(ctx, repo, parsed)
}

func (s *Syncer) SyncAllRepositories(ctx context.Context) ([]sqlcgen.Repository, error) {
	totalStarted := time.Now()
	listStarted := time.Now()
	repos, err := s.q.ListRepositories(ctx)
	if err != nil {
		logRepositorySyncPerf("list_repositories", listStarted, 0, 1, "error")
		logRepositorySyncPerf("total", totalStarted, 0, 1, "error")
		return nil, err
	}
	logRepositorySyncPerf("list_repositories", listStarted, len(repos), 0, "success")

	// Fetch network indexes concurrently, but apply them to SQLite in the
	// repository's original order. This keeps mirrored-package ownership
	// deterministic and avoids concurrent writes to the same extension rows.
	fetches := make([]repositoryIndexFetch, len(repos))
	remoteCount := 0
	for _, repo := range repos {
		if !strings.HasPrefix(repo.IndexUrl, "local:") {
			remoteCount++
		}
	}

	fetchStarted := time.Now()
	if remoteCount > 0 {
		workerCount := remoteCount
		if workerCount > repositoryIndexConcurrency {
			workerCount = repositoryIndexConcurrency
		}
		jobs := make(chan int)
		var workers sync.WaitGroup
		workers.Add(workerCount)
		for worker := 0; worker < workerCount; worker++ {
			go func() {
				defer workers.Done()
				for index := range jobs {
					fetches[index].extensions, fetches[index].err = repository.FetchIndexContext(ctx, repos[index].IndexUrl)
				}
			}()
		}

		for index, repo := range repos {
			if strings.HasPrefix(repo.IndexUrl, "local:") {
				continue
			}
			select {
			case jobs <- index:
			case <-ctx.Done():
				close(jobs)
				workers.Wait()
				logRepositorySyncPerf("fetch_indexes", fetchStarted, remoteCount, 0, "cancelled")
				logRepositorySyncPerf("total", totalStarted, len(repos), 0, "cancelled")
				return nil, ctx.Err()
			}
		}
		close(jobs)
		workers.Wait()
		if err := ctx.Err(); err != nil {
			logRepositorySyncPerf("fetch_indexes", fetchStarted, remoteCount, 0, "cancelled")
			logRepositorySyncPerf("total", totalStarted, len(repos), 0, "cancelled")
			return nil, err
		}
	}

	fetchFailures := 0
	fetchedCount := 0
	for index, repo := range repos {
		if strings.HasPrefix(repo.IndexUrl, "local:") {
			continue
		}
		if fetches[index].err != nil {
			fetchFailures++
			continue
		}
		fetchedCount++
	}
	fetchStatus := "success"
	if fetchFailures > 0 {
		fetchStatus = "partial"
	}
	logRepositorySyncPerf("fetch_indexes", fetchStarted, remoteCount, fetchFailures, fetchStatus)

	applyStarted := time.Now()
	out := make([]sqlcgen.Repository, len(repos))
	applyFailures := 0
	for index, repo := range repos {
		if strings.HasPrefix(repo.IndexUrl, "local:") {
			out[index] = repo
			continue
		}
		if fetches[index].err != nil {
			log.Printf("sync repository %d (%s): %v", repo.ID, repo.IndexUrl, fetches[index].err)
			out[index] = repo
			continue
		}
		updated, err := s.syncFetchedRepository(ctx, repo, fetches[index].extensions)
		if err != nil {
			applyFailures++
			log.Printf("sync repository %d (%s): %v", repo.ID, repo.IndexUrl, err)
			out[index] = repo
			continue
		}
		out[index] = updated
	}
	applyStatus := "success"
	if applyFailures > 0 {
		applyStatus = "partial"
	}
	logRepositorySyncPerf("apply_indexes", applyStarted, fetchedCount, applyFailures, applyStatus)

	totalFailures := fetchFailures + applyFailures
	totalStatus := "success"
	if totalFailures > 0 {
		totalStatus = "partial"
	}
	logRepositorySyncPerf("total", totalStarted, len(repos), totalFailures, totalStatus)
	return out, nil
}

const sideloadRepoURL = "local:sideload"

func (s *Syncer) getOrCreateSideloadRepo(ctx context.Context) (sqlcgen.Repository, error) {
	return s.ensureRepository(ctx, sideloadRepoURL, "Sideloaded", "manga")
}

func (s *Syncer) InstallExternalExtension(ctx context.Context, c *sandbox.Client, url string) (sqlcgen.Extension, error) {
	ext := "apk"
	switch {
	case strings.HasSuffix(url, ".jar"):
		ext = "jar"
	case strings.HasSuffix(url, ".js"):
		ext = "js"
	}

	stageStarted := time.Now()
	tempPath, err := s.SideloadTempPath(ext)
	logExtensionPerf("install_external", "temp_path_create", stageStarted, err)
	if err != nil {
		return sqlcgen.Extension{}, err
	}

	stageStarted = time.Now()
	err = outbound.DownloadFile(ctx, outbound.Client, url, tempPath)
	logExtensionPerf("install_external", "external_download", stageStarted, err)
	if err != nil {
		return sqlcgen.Extension{}, fmt.Errorf("downloading %s: %w", url, err)
	}
	defer os.Remove(tempPath)
	return s.InstallExtensionFile(ctx, c, tempPath)
}

func (s *Syncer) SideloadTempPath(ext string) (string, error) {
	tempDir := filepath.Join(s.cacheDir, "sideload-tmp")
	if err := os.MkdirAll(tempDir, 0o755); err != nil {
		return "", fmt.Errorf("creating temp dir: %w", err)
	}
	return filepath.Join(tempDir, fmt.Sprintf("sideload-%d.%s", time.Now().UnixNano(), ext)), nil
}

// The sandbox keeps its own copy, so path can be deleted afterwards.
func (s *Syncer) InstallExtensionFile(ctx context.Context, c *sandbox.Client, path string) (sqlcgen.Extension, error) {
	stageStarted := time.Now()
	meta, err := c.PeekExtension(ctx, path)
	logExtensionPerf("sideload", "sandbox_inspect_file", stageStarted, err)
	if err != nil {
		return sqlcgen.Extension{}, fmt.Errorf("inspecting extension: %w", err)
	}

	stageStarted = time.Now()
	repo, err := s.getOrCreateSideloadRepo(ctx)
	logExtensionPerf("sideload", "repository_lookup", stageStarted, err)
	if err != nil {
		return sqlcgen.Extension{}, fmt.Errorf("getting sideload repository: %w", err)
	}

	contentType := strings.ToLower(meta.ContentType.String())

	stageStarted = time.Now()
	saved, err := s.q.UpsertSideloadedExtension(ctx, sqlcgen.UpsertSideloadedExtensionParams{
		RepositoryID: repo.ID,
		PackageName:  meta.PackageName,
		Name:         meta.Name,
		Version:      "unknown",
		ContentType:  contentType,
		Lang:         strings.ToLower(strings.TrimSpace(meta.Lang)),
	})
	logExtensionPerf("sideload", "database_upsert", stageStarted, err)
	if err != nil {
		return sqlcgen.Extension{}, fmt.Errorf("upsert extension: %w", err)
	}

	stageStarted = time.Now()
	installed, err := s.q.MarkExtensionInstalled(ctx, sqlcgen.MarkExtensionInstalledParams{
		JarPath: sql.NullString{String: "", Valid: false},
		ID:      saved.ID,
	})
	logExtensionPerf("sideload", "database_mark_installed", stageStarted, err)
	if err != nil {
		return sqlcgen.Extension{}, err
	}

	// PeekExtension uses and removes its own one-shot inspection ID. The installed copy
	// is now loaded directly under the persistent local row ID.
	loaded, err := c.LoadExtensions(ctx, []*sandboxv1.ExtensionToLoad{{
		ExtensionId: RuntimeExtensionIDForExtension(installed, 0),
		JarPath:     path,
		ContentType: sandbox.ContentTypeToProto(installed.ContentType),
		Lang:        installed.Lang,
	}})
	if err != nil {
		return installed, fmt.Errorf("load sideloaded extension under local runtime ID: %w", err)
	}
	if len(loaded.GetExtensions()) == 0 {
		return installed, fmt.Errorf("sandbox did not return a loaded extension for %s", installed.PackageName)
	}
	return s.PersistExtensionVariants(ctx, installed, loaded.GetExtensions()), nil
}

func (s *Syncer) RenameRepository(ctx context.Context, id int64, name string) (sqlcgen.Repository, error) {
	return s.q.UpdateRepositoryName(ctx, sqlcgen.UpdateRepositoryNameParams{
		Name: nullString(name),
		ID:   id,
	})
}

func (s *Syncer) DeleteRepository(ctx context.Context, id int64) error {
	s.repositoryAddMu.Lock()
	defer s.repositoryAddMu.Unlock()

	var indexURL string
	if err := s.db.QueryRowContext(ctx, `SELECT index_url FROM repositories WHERE id = ?`, id).Scan(&indexURL); err != nil {
		return fmt.Errorf("find repository %d before archive: %w", id, err)
	}
	if indexURL == sideloadRepoURL {
		return errors.New("the Sideloaded namespace cannot be archived")
	}
	if _, err := s.db.ExecContext(ctx, `
		UPDATE repositories SET archived_at = COALESCE(archived_at, CURRENT_TIMESTAMP)
		WHERE id = ?
	`, id); err != nil {
		return fmt.Errorf("archive repository %d: %w", id, err)
	}
	return nil
}

func (s *Syncer) ListAvailableExtensions(ctx context.Context, repositoryID int64) ([]sqlcgen.Extension, error) {
	return s.q.ListExtensionsByRepository(ctx, repositoryID)
}

type ExtensionQuery struct {
	RepositoryID *int64
	ContentType  string
	Lang         string
	Search       string
	Installed    *bool
	Limit        int64
	Offset       int64
}

func (s *Syncer) QueryExtensions(ctx context.Context, q ExtensionQuery) ([]sqlcgen.Extension, int64, error) {
	if q.Limit <= 0 || q.Limit > 200 {
		q.Limit = 60
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	repoID := sql.NullInt64{}
	if q.RepositoryID != nil {
		repoID = sql.NullInt64{Int64: *q.RepositoryID, Valid: true}
	}
	ct := sql.NullString{}
	if q.ContentType != "" {
		ct = sql.NullString{String: q.ContentType, Valid: true}
	}
	lang := sql.NullString{}
	if q.Lang != "" {
		lang = sql.NullString{String: strings.ToLower(strings.TrimSpace(q.Lang)), Valid: true}
	}
	installed := sql.NullBool{}
	if q.Installed != nil {
		installed = sql.NullBool{Bool: *q.Installed, Valid: true}
	}
	search := sql.NullString{}
	if s := strings.TrimSpace(q.Search); s != "" {
		search = sql.NullString{String: s, Valid: true}
	}

	total, err := s.q.CountExtensions(ctx, sqlcgen.CountExtensionsParams{
		RepositoryID: repoID,
		ContentType:  ct,
		Lang:         lang,
		Installed:    installed,
		Search:       search,
	})
	if err != nil {
		return nil, 0, err
	}
	items, err := s.q.QueryExtensions(ctx, sqlcgen.QueryExtensionsParams{
		RepositoryID: repoID,
		ContentType:  ct,
		Lang:         lang,
		Installed:    installed,
		Search:       search,
		Lim:          q.Limit,
		Off:          q.Offset,
	})
	if err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func (s *Syncer) ExtensionLanguages(ctx context.Context, q ExtensionQuery) ([]string, error) {
	repoID := sql.NullInt64{}
	if q.RepositoryID != nil {
		repoID = sql.NullInt64{Int64: *q.RepositoryID, Valid: true}
	}
	ct := sql.NullString{}
	if q.ContentType != "" {
		ct = sql.NullString{String: q.ContentType, Valid: true}
	}
	installed := sql.NullBool{}
	if q.Installed != nil {
		installed = sql.NullBool{Bool: *q.Installed, Valid: true}
	}
	search := sql.NullString{}
	if s := strings.TrimSpace(q.Search); s != "" {
		search = sql.NullString{String: s, Valid: true}
	}
	return s.q.ListExtensionLanguages(ctx, sqlcgen.ListExtensionLanguagesParams{
		RepositoryID: repoID,
		ContentType:  ct,
		Installed:    installed,
		Search:       search,
	})
}

func extensionDownloadTarget(ext sqlcgen.Extension, preferAPK bool) (url string, fileExt string, err error) {
	if ext.ContentType == "novel" && strings.HasSuffix(ext.JarUrl.String, ".js") {
		return ext.JarUrl.String, "js", nil
	}
	if preferAPK && ext.ApkUrl != "" {
		return ext.ApkUrl, "apk", nil
	}
	if ext.JarUrl.Valid && ext.JarUrl.String != "" {
		return ext.JarUrl.String, "jar", nil
	}
	if ext.ApkUrl != "" {
		return ext.ApkUrl, "apk", nil
	}
	return "", "", fmt.Errorf("extension %s has no jar_url or apk_url", ext.PackageName)
}

func logExtensionPerf(operation, stage string, started time.Time, err error) {
	status := "success"
	if err != nil {
		status = "error"
	}
	log.Printf("extension_perf operation=%s stage=%s duration_ms=%d status=%s",
		operation, stage, time.Since(started).Milliseconds(), status)
}

// InstallExtension keeps the package-name API for older callers. New GraphQL paths
// resolve the local row first and call InstallExtensionByID to avoid name ambiguity.
func (s *Syncer) InstallExtension(ctx context.Context, packageName string) (sqlcgen.Extension, error) {
	if !repository.IsValidPackageName(packageName) {
		return sqlcgen.Extension{}, fmt.Errorf("invalid package name: %q", packageName)
	}
	ext, err := s.GetExtensionByPackageName(ctx, packageName)
	if err != nil {
		return sqlcgen.Extension{}, fmt.Errorf("lookup extension %s: %w", packageName, err)
	}
	return s.InstallExtensionByID(ctx, ext.ID)
}

func (s *Syncer) InstallExtensionByID(ctx context.Context, extensionID int64) (sqlcgen.Extension, error) {
	stageStarted := time.Now()
	ext, err := s.q.GetExtension(ctx, extensionID)
	logExtensionPerf("install", "extension_lookup", stageStarted, err)
	if err != nil {
		return sqlcgen.Extension{}, fmt.Errorf("lookup extension %d: %w", extensionID, err)
	}

	lockStarted := time.Now()
	lock := s.lockFor(fmt.Sprintf("extension:%d", extensionID))
	lock.Lock()
	logExtensionPerf("install", "extension_lock_wait", lockStarted, nil)
	defer lock.Unlock()
	ext, err = s.q.GetExtension(ctx, extensionID)
	if err != nil {
		return sqlcgen.Extension{}, fmt.Errorf("reload extension %d after lock: %w", extensionID, err)
	}

	stageStarted = time.Now()
	downloadURL, fileExt, err := extensionDownloadTarget(ext, s.preferAPK)
	logExtensionPerf("install", "artifact_select", stageStarted, err)
	if err != nil {
		return sqlcgen.Extension{}, err
	}

	stageStarted = time.Now()
	path, err := repository.DownloadExtensionFileContext(ctx, s.cacheDir, RuntimeExtensionIDForExtension(ext, 0), ext.Version, downloadURL, fileExt)
	logExtensionPerf("install", "artifact_download_or_cache", stageStarted, err)
	if err != nil {
		return sqlcgen.Extension{}, err
	}

	oldPath := ext.JarPath
	stageStarted = time.Now()
	installed, err := s.q.MarkExtensionInstalled(ctx, sqlcgen.MarkExtensionInstalledParams{
		JarPath: nullString(path),
		ID:      ext.ID,
	})
	logExtensionPerf("install", "database_mark_installed", stageStarted, err)
	if err != nil {
		return sqlcgen.Extension{}, err
	}
	if oldPath.Valid && oldPath.String != "" && oldPath.String != path {
		_ = os.Remove(oldPath.String)
	}
	return installed, nil
}

// UninstallExtension is retained for callers that still identify a source by package name.
func (s *Syncer) UninstallExtension(ctx context.Context, packageName string) (sqlcgen.Extension, error) {
	if !repository.IsValidPackageName(packageName) {
		return sqlcgen.Extension{}, fmt.Errorf("invalid package name: %q", packageName)
	}
	ext, err := s.GetExtensionByPackageName(ctx, packageName)
	if err != nil {
		return sqlcgen.Extension{}, fmt.Errorf("lookup extension %s: %w", packageName, err)
	}
	return s.UninstallExtensionByID(ctx, ext.ID)
}

func (s *Syncer) UninstallExtensionByID(ctx context.Context, extensionID int64) (sqlcgen.Extension, error) {
	ext, err := s.q.GetExtension(ctx, extensionID)
	if err != nil {
		return sqlcgen.Extension{}, fmt.Errorf("lookup extension %d: %w", extensionID, err)
	}
	lock := s.lockFor(fmt.Sprintf("extension:%d", extensionID))
	lock.Lock()
	defer lock.Unlock()
	ext, err = s.q.GetExtension(ctx, extensionID)
	if err != nil {
		return sqlcgen.Extension{}, fmt.Errorf("reload extension %d after lock: %w", extensionID, err)
	}
	updated, err := s.q.MarkExtensionUninstalled(ctx, extensionID)
	if err != nil {
		return sqlcgen.Extension{}, err
	}
	s.removeExtensionFiles(ext)
	return updated, nil
}

func (s *Syncer) removeExtensionFiles(ext sqlcgen.Extension) {
	if ext.JarPath.Valid && ext.JarPath.String != "" {
		if err := os.Remove(ext.JarPath.String); err != nil && !os.IsNotExist(err) {
			log.Printf("uninstall: removing %s: %v", ext.JarPath.String, err)
		}
	}
	// The recorded JarPath is the authoritative artifact for this local extension row.
	// Do not glob by packageName: another repository may publish the same package.

}

func (s *Syncer) ListInstalledExtensions(ctx context.Context) ([]sqlcgen.Extension, error) {
	return s.q.ListInstalledExtensions(ctx)
}

func (s *Syncer) PersistExtensionMeta(ctx context.Context, ext sqlcgen.Extension, loaded *sandboxv1.Extension) sqlcgen.Extension {
	if loaded == nil {
		return ext
	}
	if supportsLatest := loaded.GetSupportsLatest(); supportsLatest != ext.SupportsLatest {
		updated, err := s.q.UpdateExtensionSupportsLatest(ctx, sqlcgen.UpdateExtensionSupportsLatestParams{
			SupportsLatest: supportsLatest,
			ID:             ext.ID,
		})
		if err != nil {
			log.Printf("sync: persisting supportsLatest for %s failed: %v", ext.PackageName, err)
		} else {
			ext = updated
		}
	}
	if baseURL := loaded.GetBaseUrl(); baseURL != "" && baseURL != ext.BaseUrl {
		updated, err := s.q.UpdateExtensionBaseURL(ctx, sqlcgen.UpdateExtensionBaseURLParams{
			BaseUrl: baseURL,
			ID:      ext.ID,
		})
		if err != nil {
			log.Printf("sync: persisting baseUrl for %s failed: %v", ext.PackageName, err)
		} else {
			ext = updated
		}
	}
	if sourceID := loaded.GetSourceId(); sourceID != 0 && sourceID != ext.SourceID {
		updated, err := s.q.UpdateExtensionSourceID(ctx, sqlcgen.UpdateExtensionSourceIDParams{
			SourceID: sourceID,
			ID:       ext.ID,
		})
		if err != nil {
			log.Printf("sync: persisting sourceId for %s failed: %v", ext.PackageName, err)
		} else {
			ext = updated
		}
	}
	return ext
}

// PersistExtensionVariants stores every source the extension factory registered. The
// preferred (English when available) variant remains the compatibility default on extensions.
func (s *Syncer) PersistExtensionVariants(ctx context.Context, ext sqlcgen.Extension, loaded []*sandboxv1.Extension) sqlcgen.Extension {
	if len(loaded) == 0 {
		return ext
	}
	preferredIndex := -1
	for i, source := range loaded {
		if source == nil || source.GetSourceId() == 0 {
			continue
		}
		if preferredIndex == -1 {
			preferredIndex = i
		}
		if strings.EqualFold(strings.TrimSpace(source.GetLang()), "en") {
			preferredIndex = i
			break
		}
	}
	if preferredIndex < 0 {
		return ext
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("sync: begin source-variant transaction for %s failed: %v", ext.PackageName, err)
		return ext
	}
	defer tx.Rollback()
	qtx := s.q.WithTx(tx)
	if err := qtx.MarkExtensionSourceVariantsUnavailableByExtensionID(ctx, ext.ID); err != nil {
		log.Printf("sync: marking previous source variants unavailable for %s failed: %v", ext.PackageName, err)
		return ext
	}
	for i, source := range loaded {
		if source == nil || source.GetSourceId() == 0 {
			continue
		}
		variant := sqlcgen.ExtensionSourceVariant{
			PackageName:    ext.PackageName,
			SourceID:       source.GetSourceId(),
			ExtensionID:    sql.NullInt64{Int64: ext.ID, Valid: true},
			Name:           ext.Name,
			Lang:           source.GetLang(),
			IconUrl:        ext.IconUrl,
			ContentType:    ext.ContentType,
			SupportsLatest: source.GetSupportsLatest(),
			BaseUrl:        source.GetBaseUrl(),
			IsPreferred:    i == preferredIndex,
		}
		if err := qtx.UpsertExtensionSourceVariant(ctx, variant); err != nil {
			log.Printf("sync: saving source variant %s/%d failed: %v", ext.PackageName, variant.SourceID, err)
			return ext
		}
	}
	preferred := loaded[preferredIndex]
	if preferred != nil && preferred.GetSourceId() != 0 {
		if _, err := qtx.UpdateExtensionSourceID(ctx, sqlcgen.UpdateExtensionSourceIDParams{SourceID: preferred.GetSourceId(), ID: ext.ID}); err != nil {
			log.Printf("sync: setting preferred source for %s failed: %v", ext.PackageName, err)
			return ext
		}
		if _, err := qtx.UpdateExtensionSupportsLatest(ctx, sqlcgen.UpdateExtensionSupportsLatestParams{SupportsLatest: preferred.GetSupportsLatest(), ID: ext.ID}); err != nil {
			log.Printf("sync: setting preferred latest support for %s failed: %v", ext.PackageName, err)
			return ext
		}
		if preferred.GetBaseUrl() != "" {
			if _, err := qtx.UpdateExtensionBaseURL(ctx, sqlcgen.UpdateExtensionBaseURLParams{BaseUrl: preferred.GetBaseUrl(), ID: ext.ID}); err != nil {
				log.Printf("sync: setting preferred base URL for %s failed: %v", ext.PackageName, err)
				return ext
			}
		}
	}
	if err := tx.Commit(); err != nil {
		log.Printf("sync: committing source variants for %s failed: %v", ext.PackageName, err)
		return ext
	}
	if updated, err := s.q.GetExtension(ctx, ext.ID); err == nil {
		return updated
	}
	return ext
}

// UpdateExtension is retained for callers that still identify a source by package name.
func (s *Syncer) UpdateExtension(ctx context.Context, packageName string) (sqlcgen.Extension, error) {
	if !repository.IsValidPackageName(packageName) {
		return sqlcgen.Extension{}, fmt.Errorf("invalid package name: %q", packageName)
	}
	ext, err := s.GetExtensionByPackageName(ctx, packageName)
	if err != nil {
		return sqlcgen.Extension{}, fmt.Errorf("lookup extension %s: %w", packageName, err)
	}
	return s.UpdateExtensionByID(ctx, ext.ID)
}

func (s *Syncer) UpdateExtensionByID(ctx context.Context, extensionID int64) (sqlcgen.Extension, error) {
	stageStarted := time.Now()
	ext, err := s.q.GetExtension(ctx, extensionID)
	logExtensionPerf("update", "extension_lookup", stageStarted, err)
	if err != nil {
		return sqlcgen.Extension{}, fmt.Errorf("lookup extension %d: %w", extensionID, err)
	}

	lockStarted := time.Now()
	lock := s.lockFor(fmt.Sprintf("extension:%d", extensionID))
	lock.Lock()
	logExtensionPerf("update", "extension_lock_wait", lockStarted, nil)
	defer lock.Unlock()
	ext, err = s.q.GetExtension(ctx, extensionID)
	if err != nil {
		return sqlcgen.Extension{}, fmt.Errorf("reload extension %d after lock: %w", extensionID, err)
	}

	stageStarted = time.Now()
	downloadURL, fileExt, err := extensionDownloadTarget(ext, s.preferAPK)
	logExtensionPerf("update", "artifact_select", stageStarted, err)
	if err != nil {
		return sqlcgen.Extension{}, err
	}

	oldPath := ext.JarPath
	stageStarted = time.Now()
	path, err := repository.DownloadExtensionFileContext(ctx, s.cacheDir, RuntimeExtensionIDForExtension(ext, 0), ext.Version, downloadURL, fileExt)
	logExtensionPerf("update", "artifact_download_or_cache", stageStarted, err)
	if err != nil {
		return sqlcgen.Extension{}, err
	}

	stageStarted = time.Now()
	updated, err := s.q.MarkExtensionUpdated(ctx, sqlcgen.MarkExtensionUpdatedParams{
		JarPath: nullString(path),
		ID:      ext.ID,
	})
	logExtensionPerf("update", "database_mark_updated", stageStarted, err)
	if err != nil {
		return sqlcgen.Extension{}, err
	}

	if oldPath.Valid && oldPath.String != path {
		_ = os.Remove(oldPath.String)
	}
	return updated, nil
}


func nullString(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func (s *Syncer) SetReadingStatus(ctx context.Context, libraryEntryID int64, systemKey string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin reading status tx: %w", err)
	}
	defer tx.Rollback()

	qtx := s.q.WithTx(tx)

	folder, err := qtx.GetFolderBySystemKey(ctx, sql.NullString{String: systemKey, Valid: true})
	if err != nil {
		return fmt.Errorf("get folder %q: %w", systemKey, err)
	}
	if folder.Kind != "reading_status" {
		return fmt.Errorf("folder %q is not a reading-status folder (kind=%s)", systemKey, folder.Kind)
	}

	if err := qtx.RemoveMediaFromFoldersByKind(ctx, sqlcgen.RemoveMediaFromFoldersByKindParams{
		MediaID: libraryEntryID,
		Kind:    "reading_status",
	}); err != nil {
		return fmt.Errorf("remove existing reading status: %w", err)
	}

	if err := qtx.AddMediaToFolder(ctx, sqlcgen.AddMediaToFolderParams{
		MediaID:  libraryEntryID,
		FolderID: folder.ID,
	}); err != nil {
		return fmt.Errorf("add to folder %q: %w", systemKey, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit reading status tx: %w", err)
	}
	return nil
}

func sandboxExtensionID(extensionRowID int64, sourceID int64) string {
	if extensionRowID <= 0 {
		return ""
	}
	base := fmt.Sprintf("ext-%d", extensionRowID)
	if sourceID <= 0 {
		return base
	}
	return fmt.Sprintf("%s@%d", base, sourceID)
}

// legacySourceNeedsVariantDetailsRefresh identifies an extension source imported
// before language-specific Source IDs were persisted. The first explicit
// non-default open refreshes its listing; subsequent opens stay on the cache path.
func legacySourceNeedsVariantDetailsRefresh(src sqlcgen.MediaSource, selectedSourceID, preferredSourceID int64) bool {
	return selectedSourceID > 0 &&
		selectedSourceID != preferredSourceID &&
		src.Kind == "extension" &&
		!src.LegacySourceID.Valid
}

// RuntimeExtensionID returns the device-local sandbox key for one extension row.
// It intentionally derives identity from the local database ID, never package metadata.
func RuntimeExtensionID(extensionRowID, sourceID int64) string {
	return sandboxExtensionID(extensionRowID, sourceID)
}

// ResolveMedia preserves compatibility for callers that still address the default language.
// ResolveMedia remains as a compatibility wrapper for legacy package-name callers.
func (s *Syncer) ResolveMedia(ctx context.Context, c *sandbox.Client, packageName, sourceEntryID string, syncChapters bool) (sqlcgen.Medium, error) {
	ext, err := s.GetExtensionByPackageName(ctx, packageName)
	if err != nil {
		return sqlcgen.Medium{}, fmt.Errorf("lookup extension %s: %w", packageName, err)
	}
	return s.ResolveMediaForExtension(ctx, c, ext, ext.SourceID, sourceEntryID, syncChapters)
}

// ResolveMediaForSource remains for legacy package-name callers.
func (s *Syncer) ResolveMediaForSource(ctx context.Context, c *sandbox.Client, packageName string, sourceID int64, sourceEntryID string, syncChapters bool) (sqlcgen.Medium, error) {
	ext, err := s.GetExtensionByPackageName(ctx, packageName)
	if err != nil {
		return sqlcgen.Medium{}, fmt.Errorf("lookup extension %s: %w", packageName, err)
	}
	return s.ResolveMediaForExtension(ctx, c, ext, sourceID, sourceEntryID, syncChapters)
}

// syncResolvedMediaSourceChapters syncs chapters from the exact selected source variant.
// If a source row disappeared during an extension update, it reattaches that exact
// identity to the already-resolved media instead of falling back to the active source.
func (s *Syncer) syncResolvedMediaSourceChapters(ctx context.Context, c *sandbox.Client, mediaID int64, ext sqlcgen.Extension, sourceID int64, externalID string) error {
	src, err := s.q.GetMediaSourceByExtensionID(ctx, sqlcgen.GetMediaSourceByExtensionIDParams{
		ExtensionID: ext.ID,
		ExternalID: externalID,
		LegacySourceID: sourceID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		selected := ext
		selected.SourceID = sourceID
		details, detailsErr := c.GetDetails(ctx, RuntimeExtensionIDForExtension(selected, sourceID), externalID)
		if detailsErr != nil {
			return fmt.Errorf("restore source %d/%s@%d for media %d: fetch selected-variant details: %w", ext.ID, externalID, sourceID, mediaID, detailsErr)
		}
		attached, attachErr := s.titles.Attach(ctx, mediaID, listingFromDetails(selected, details), false)
		if attachErr != nil {
			return fmt.Errorf("restore source %d/%s@%d for media %d: attach selected variant: %w", ext.ID, externalID, sourceID, mediaID, attachErr)
		}
		if attached.MediaID != mediaID {
			return fmt.Errorf("restore source %d/%s@%d resolved to media %d, expected %d", ext.ID, externalID, sourceID, attached.MediaID, mediaID)
		}
		src = attached
		log.Printf("sync: restored missing source link extension=%d source=%d media=%d", ext.ID, sourceID, mediaID)
	} else if err != nil {
		return fmt.Errorf("get source %d/%s@%d for media %d: %w", ext.ID, externalID, sourceID, mediaID, err)
	}
	if src.MediaID != mediaID {
		return fmt.Errorf("source %d/%s@%d belongs to media %d, not %d", ext.ID, externalID, sourceID, src.MediaID, mediaID)
	}
	if err := s.syncSourceChapters(ctx, c, src); err != nil {
		return fmt.Errorf("sync chapters for source %d of media %d: %w", src.ID, mediaID, err)
	}
	return nil
}

// ResolveMediaForExtension resolves one exact extension variant. Chapter sync must
// stay scoped to that source; SyncChapters intentionally uses the media's active
// source and would silently replace the language variant the caller selected.
func (s *Syncer) ResolveMediaForExtension(ctx context.Context, c *sandbox.Client, ext sqlcgen.Extension, sourceID int64, sourceEntryID string, syncChapters bool) (sqlcgen.Medium, error) {
	preferredSourceID := ext.SourceID
	if sourceID == 0 {
		sourceID = preferredSourceID
	}
	ext.SourceID = sourceID
	if sourceID != 0 {
		variant, vErr := s.q.GetExtensionSourceVariantByExtensionID(ctx, ext.ID, sourceID)
		if vErr == nil {
			if !variant.ExtensionID.Valid || variant.ExtensionID.Int64 != ext.ID {
				return sqlcgen.Medium{}, fmt.Errorf("source variant %s/%d does not belong to extension %d", ext.PackageName, sourceID, ext.ID)
			}
			if !variant.Available {
				return sqlcgen.Medium{}, fmt.Errorf("source variant %s/%d is unavailable", ext.PackageName, sourceID)
			}
			ext.SourceID = variant.SourceID
			ext.Lang = variant.Lang
			ext.SupportsLatest = variant.SupportsLatest
			ext.BaseUrl = variant.BaseUrl
		} else if !errors.Is(vErr, sql.ErrNoRows) || sourceID != preferredSourceID {
			return sqlcgen.Medium{}, fmt.Errorf("lookup source variant %s/%d: %w", ext.PackageName, sourceID, vErr)
		}
	}

	existing, err := s.q.GetMediaByExtensionID(ctx, sqlcgen.GetMediaByExtensionIDParams{
		ExtensionID: ext.ID, ExternalID: sourceEntryID, LegacySourceID: sourceID,
	})
	if err == nil && existing.DetailsFetchedAt.Valid {
		// A pre-variant library row may have a cached listing but no persisted
		// SourceID. Hydrate it once through the exact selected variant before
		// returning the cache, so a PT-BR route cannot inherit English details.
		if sourceID > 0 {
			src, sourceErr := s.q.GetMediaSourceByExtensionID(ctx, sqlcgen.GetMediaSourceByExtensionIDParams{
				ExtensionID: ext.ID, ExternalID: sourceEntryID, LegacySourceID: sourceID,
			})
			if sourceErr != nil && !errors.Is(sourceErr, sql.ErrNoRows) {
				return sqlcgen.Medium{}, fmt.Errorf("get selected source %s/%s@%d: %w", ext.PackageName, sourceEntryID, sourceID, sourceErr)
			}
			if sourceErr == nil && src.Kind == "extension" && !src.LegacySourceID.Valid && sourceID > 0 {
				// resolveExtension overlays ext.SourceID with the requested route variant.
				// Read the stored owner row only for an unbound legacy source so we can
				// distinguish the default language from an explicitly selected variant.
				owner, ownerErr := s.q.GetExtension(ctx, ext.ID)
				if ownerErr != nil {
					return sqlcgen.Medium{}, fmt.Errorf("get preferred source identity for extension %d: %w", ext.ID, ownerErr)
				}
				if legacySourceNeedsVariantDetailsRefresh(src, sourceID, owner.SourceID) {
					details, detailsErr := c.GetDetails(ctx, RuntimeExtensionIDForExtension(ext, sourceID), sourceEntryID)
					if detailsErr != nil {
						return sqlcgen.Medium{}, fmt.Errorf("refresh legacy source details for %s/%s@%d: %w", ext.PackageName, sourceEntryID, sourceID, detailsErr)
					}
					refreshed, refreshErr := s.upsertEntryFromDetails(ctx, c, ext, details)
					if refreshErr != nil {
						return sqlcgen.Medium{}, fmt.Errorf("update legacy source details for %s/%s@%d: %w", ext.PackageName, sourceEntryID, sourceID, refreshErr)
					}
					if refreshed.ID != existing.ID {
						return sqlcgen.Medium{}, fmt.Errorf("selected source %s/%s@%d resolved to media %d, expected %d", ext.PackageName, sourceEntryID, sourceID, refreshed.ID, existing.ID)
					}
					existing = refreshed
				}
			}
		}
		if syncChapters {
			if err := s.syncResolvedMediaSourceChapters(ctx, c, existing.ID, ext, sourceID, sourceEntryID); err != nil {
				return sqlcgen.Medium{}, err
			}
		}
		_ = s.q.TouchMediaViewed(ctx, existing.ID)
		return s.q.GetMedia(ctx, existing.ID)
	}

	details, err := c.GetDetails(ctx, RuntimeExtensionIDForExtension(ext, sourceID), sourceEntryID)
	if err != nil {
		return sqlcgen.Medium{}, fmt.Errorf("get details for %s/%s@%d: %w", ext.PackageName, sourceEntryID, sourceID, err)
	}
	entry, err := s.upsertEntryFromDetails(ctx, c, ext, details)
	if err != nil {
		return sqlcgen.Medium{}, err
	}
	if syncChapters {
		if err := s.syncResolvedMediaSourceChapters(ctx, c, entry.ID, ext, sourceID, sourceEntryID); err != nil {
			return sqlcgen.Medium{}, err
		}
	}
	_ = s.q.TouchMediaViewed(ctx, entry.ID)
	return s.q.GetMedia(ctx, entry.ID)
}

func (s *Syncer) SetInLibrary(ctx context.Context, c *sandbox.Client, mediaID int64, inLibrary bool) (sqlcgen.Medium, error) {
	m, err := s.q.GetMedia(ctx, mediaID)
	if err != nil {
		return sqlcgen.Medium{}, fmt.Errorf("get media %d: %w", mediaID, err)
	}

	if inLibrary && !m.DetailsFetchedAt.Valid && m.ExtensionID.Valid {
		sources, err := s.q.ListMediaSources(ctx, mediaID)
		if err != nil {
			return sqlcgen.Medium{}, fmt.Errorf("list sources of media %d: %w", mediaID, err)
		}
		if len(sources) > 0 && sources[0].Kind == "extension" && sources[0].ExtensionID.Valid {
			ext, sourceID, err := s.extensionForMediaSource(ctx, sources[0])
			if err != nil {
				return sqlcgen.Medium{}, err
			}
			if _, err := s.ResolveMediaForExtension(ctx, c, ext, sourceID, sources[0].ExternalID, true); err != nil {
				return sqlcgen.Medium{}, err
			}
		}
	}

	if inLibrary {
		added, err := s.q.AddMediaToLibrary(ctx, mediaID)
		if err == nil {
			anilistrl.Go(enrichTimeout, func(ctx context.Context) { s.maybeEnrich(ctx, mediaID) })
		}
		return added, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return sqlcgen.Medium{}, err
	}
	defer tx.Rollback()
	q := s.q.WithTx(tx)
	if err := q.RemoveMediaFromAllFolders(ctx, mediaID); err != nil {
		return sqlcgen.Medium{}, fmt.Errorf("clear folders for media %d: %w", mediaID, err)
	}
	removed, err := q.RemoveMediaFromLibrary(ctx, mediaID)
	if err != nil {
		return sqlcgen.Medium{}, err
	}
	return removed, tx.Commit()
}

func (s *Syncer) AddMediaToFolder(ctx context.Context, c *sandbox.Client, mediaID, folderID int64) error {
	media, err := s.q.GetMedia(ctx, mediaID)
	if err != nil {
		return fmt.Errorf("get media %d for foldering: %w", mediaID, err)
	}
	// A title already in the library does not need another SetInLibrary write.
	// Besides being redundant, that UPDATE can contend with chapter sync and
	// background metadata work on SQLite while the user is only assigning a folder.
	if !media.AddedAt.Valid {
		if _, err := s.SetInLibrary(ctx, c, mediaID, true); err != nil {
			return fmt.Errorf("add media %d to library for foldering: %w", mediaID, err)
		}
	}
	return s.q.AddMediaToFolder(ctx, sqlcgen.AddMediaToFolderParams{MediaID: mediaID, FolderID: folderID})
}

func chapterMatcher(newChapters []sqlcgen.Chapter) func(sqlcgen.Chapter) (sqlcgen.Chapter, bool) {
	type numScan struct {
		num  float64
		scan string
	}
	byNumScan := make(map[numScan]sqlcgen.Chapter, len(newChapters))
	byNum := make(map[float64]sqlcgen.Chapter, len(newChapters))
	for _, ch := range newChapters {
		n := chapterNumber(ch)
		if n <= 0 {
			continue
		}
		if _, ok := byNum[n]; !ok {
			byNum[n] = ch
		}
		byNumScan[numScan{n, ch.Scanlator}] = ch
	}
	return func(old sqlcgen.Chapter) (sqlcgen.Chapter, bool) {
		n := chapterNumber(old)
		if n <= 0 {
			return sqlcgen.Chapter{}, false
		}
		if ch, ok := byNumScan[numScan{n, old.Scanlator}]; ok {
			return ch, true
		}
		if ch, ok := byNum[n]; ok {
			return ch, true
		}
		return sqlcgen.Chapter{}, false
	}
}

func chapterNumber(ch sqlcgen.Chapter) float64 {
	if ch.Number.Valid && ch.Number.Float64 > 0 {
		return ch.Number.Float64
	}
	if ch.Title.Valid {
		return chapternum.FromTitle(ch.Title.String)
	}
	return 0
}


func (s *Syncer) extensionForMediaSource(ctx context.Context, src sqlcgen.MediaSource) (sqlcgen.Extension, int64, error) {
	if src.Kind != "extension" || !src.ExtensionID.Valid {
		return sqlcgen.Extension{}, 0, fmt.Errorf("source %d has no installed extension", src.ID)
	}
	ext, err := s.q.GetExtension(ctx, src.ExtensionID.Int64)
	if err != nil {
		return sqlcgen.Extension{}, 0, fmt.Errorf("get extension %d for source %d: %w", src.ExtensionID.Int64, src.ID, err)
	}
	preferredSourceID := ext.SourceID
	sourceID := preferredSourceID
	if src.LegacySourceID.Valid && src.LegacySourceID.Int64 != 0 {
		sourceID = src.LegacySourceID.Int64
	}
	ext.SourceID = sourceID
	if sourceID != 0 {
		variant, variantErr := s.q.GetExtensionSourceVariantByExtensionID(ctx, ext.ID, sourceID)
		if variantErr == nil {
			if !variant.ExtensionID.Valid || variant.ExtensionID.Int64 != ext.ID {
				return sqlcgen.Extension{}, 0, fmt.Errorf("source variant %s/%d is not registered by the installed extension", ext.PackageName, sourceID)
			}
			if !variant.Available {
				return sqlcgen.Extension{}, 0, fmt.Errorf("source variant %s/%d is unavailable", ext.PackageName, sourceID)
			}
			ext.Lang = variant.Lang
			ext.SupportsLatest = variant.SupportsLatest
			ext.BaseUrl = variant.BaseUrl
		} else if !errors.Is(variantErr, sql.ErrNoRows) || sourceID != preferredSourceID {
			return sqlcgen.Extension{}, 0, fmt.Errorf("get source variant %s/%d: %w", ext.PackageName, sourceID, variantErr)
		}
	}
	return ext, sourceID, nil
}

func (s *Syncer) RefreshMetadata(ctx context.Context, c *sandbox.Client, libraryEntryID int64, syncChapters bool) (sqlcgen.Medium, error) {
	if _, err := s.q.GetMedia(ctx, libraryEntryID); err != nil {
		return sqlcgen.Medium{}, fmt.Errorf("get media %d: %w", libraryEntryID, err)
	}
	sources, err := s.q.ListMediaSources(ctx, libraryEntryID)
	if err != nil {
		return sqlcgen.Medium{}, fmt.Errorf("list sources of media %d: %w", libraryEntryID, err)
	}

	// Details come from the active source.
	if len(sources) == 0 || sources[0].Kind != "extension" || !sources[0].ExtensionID.Valid {
		return sqlcgen.Medium{}, fmt.Errorf("library entry %d has no extension (extension was removed)", libraryEntryID)
	}
	active := sources[0]
	ext, sourceID, err := s.extensionForMediaSource(ctx, active)
	if err != nil {
		return sqlcgen.Medium{}, err
	}
	details, err := c.GetDetails(ctx, RuntimeExtensionIDForExtension(ext, sourceID), active.ExternalID)
	if err != nil {
		return sqlcgen.Medium{}, fmt.Errorf("get details for %s/%s@%d: %w", ext.PackageName, active.ExternalID, sourceID, err)
	}
	if _, err := s.upsertEntryFromDetails(ctx, c, ext, details); err != nil {
		return sqlcgen.Medium{}, err
	}
	medium, err := s.q.GetMedia(ctx, libraryEntryID)
	if err != nil {
		return sqlcgen.Medium{}, err
	}

	if syncChapters {
		if _, err := s.SyncChapters(ctx, c, libraryEntryID); err != nil {
			return sqlcgen.Medium{}, fmt.Errorf("sync chapters for %d: %w", libraryEntryID, err)
		}
	}

	return medium, nil
}

func (s *Syncer) upsertEntryFromDetails(ctx context.Context, c *sandbox.Client, ext sqlcgen.Extension, details *sandboxv1.EntryDetails) (sqlcgen.Medium, error) {
	entry, src, err := s.titles.ForSource(ctx, listingFromDetails(ext, details))
	if err != nil {
		return sqlcgen.Medium{}, fmt.Errorf("upsert media details: %w", err)
	}
	// A fallback source's details describe it, not the title.
	if !isActiveSource(entry, src) {
		return entry, nil
	}

	coverURL := details.CoverUrl
	if coverURL == "" && entry.CoverPath.Valid {
		coverURL = entry.CoverPath.String
	}
	if coverURL != "" && !entry.CoverLocalPath.Valid {
		img, err := c.GetImageBytes(ctx, RuntimeExtensionIDForExtension(ext, ext.SourceID), coverURL)
		if err != nil {
			log.Printf("sync: caching cover for entry %d failed: %v", entry.ID, err)
		} else {
			coverPath, err := image.SaveBytesToFile(img.GetData(), img.GetContentType(), filepath.Join(s.mediaDir, "covers"), strconv.FormatInt(entry.ID, 10))
			if err != nil {
				log.Printf("sync: saving cover for entry %d failed: %v", entry.ID, err)
			} else if err := s.q.UpdateMediaCoverLocalPath(ctx, sqlcgen.UpdateMediaCoverLocalPathParams{
				CoverLocalPath: sql.NullString{String: coverPath, Valid: true},
				ID:             entry.ID,
			}); err != nil {
				log.Printf("sync: recording cover path for entry %d failed: %v", entry.ID, err)
			}
		}
	}

	if genres := nonEmpty(details.GetGenres()); len(genres) > 0 {
		if err := s.replaceGenres(ctx, entry.ID, genres); err != nil {
			return sqlcgen.Medium{}, err
		}
	}

	// Backgrounded: AniList lookups can take the full 15s timeout, and this runs inside mutation resolvers.
	id := entry.ID
	anilistrl.Go(enrichTimeout, func(ctx context.Context) { s.maybeEnrich(ctx, id) })
	if s.recompute != nil {
		if err := s.recompute.RecomputeMedia(ctx, id); err != nil {
			log.Printf("sync: content filter rank for media %d: %v", id, err)
		}
	}
	if refreshed, err := s.q.GetMedia(ctx, entry.ID); err == nil {
		entry = refreshed
	}
	return entry, nil
}

const enrichTimeout = 15 * time.Second

func (s *Syncer) maybeEnrich(ctx context.Context, mediaID int64) {
	if s.enricher == nil {
		return
	}
	if m, err := s.q.GetMedia(ctx, mediaID); err != nil || !m.AddedAt.Valid {
		return
	}
	if err := s.enricher.AutoEnrich(ctx, mediaID); err != nil {
		log.Printf("sync: metadata auto-enrich for media %d: %v", mediaID, err)
	}
}

func nonEmpty(s []string) []string {
	out := s[:0:0]
	for _, v := range s {
		if strings.TrimSpace(v) != "" {
			out = append(out, v)
		}
	}
	return out
}

// hydrateWait caps the wait for a never-hydrated entry; past it the DB copy is served and the fetch keeps running.
const hydrateWait = 400 * time.Millisecond

func (s *Syncer) EnsureHydrated(ctx context.Context, sc *sandbox.SupervisedClient, id int64) (sqlcgen.Medium, error) {
	m, err := s.q.GetMedia(ctx, id)
	if err != nil {
		return sqlcgen.Medium{}, err
	}
	if m.DetailsFetchedAt.Valid || !m.ExtensionID.Valid {
		return m, nil
	}

	s.runShared(fmt.Sprintf("hydrate:%d", id), func() { s.hydrateNow(context.Background(), sc, id) })

	if fresh, err := s.q.GetMedia(ctx, id); err == nil {
		return fresh, nil
	}
	return m, nil
}

// runShared runs fn once for all concurrent callers of key, waiting at most hydrateWait while it finishes in the background.
func (s *Syncer) runShared(key string, fn func()) {
	done := s.fetches.DoChan(key, func() (any, error) {
		fn()
		return nil, nil
	})
	select {
	case <-done:
	case <-time.After(hydrateWait):
	}
}

func (s *Syncer) hydrateNow(ctx context.Context, sc *sandbox.SupervisedClient, id int64) {
	m, err := s.q.GetMedia(ctx, id)
	if err != nil || m.DetailsFetchedAt.Valid {
		return
	}
	sources, err := s.q.ListMediaSources(ctx, id)
	if err != nil || len(sources) == 0 {
		log.Printf("hydrate media %d: list sources: %v", id, err)
		return
	}
	active := sources[0]
	ext, sourceID, err := s.extensionForMediaSource(ctx, active)
	if err != nil {
		log.Printf("hydrate media %d: %v", id, err)
		return
	}
	c, err := sc.Ensure(ctx)
	if err != nil {
		log.Printf("hydrate media %d: sandbox unavailable: %v", id, err)
		return
	}
	details, err := c.GetDetails(ctx, RuntimeExtensionIDForExtension(ext, sourceID), active.ExternalID)
	if err != nil {
		log.Printf("hydrate media %d: get details for %s/%s@%d: %v", id, ext.PackageName, active.ExternalID, sourceID, err)
		return
	}
	if _, err := s.upsertEntryFromDetails(ctx, c, ext, details); err != nil {
		log.Printf("hydrate media %d: %v", id, err)
	}
}

// beginChapterSync makes implicit/background chapter loading and explicit foreground
// refreshes share one in-flight source fetch per media. In particular, Media starts
// EnsureChapters in the background while Moku's progressive page loader can issue
// SyncChapters immediately afterwards; both must not write the same chapter rows.
func (s *Syncer) beginChapterSync(mediaID int64, fn func() ([]sqlcgen.Chapter, error)) <-chan singleflight.Result {
	return s.chapterFetches.DoChan(fmt.Sprintf("chapters:%d", mediaID), func() (any, error) {
		return fn()
	})
}

func (s *Syncer) waitChapterSync(ctx context.Context, resultCh <-chan singleflight.Result) ([]sqlcgen.Chapter, error) {
	select {
	case result := <-resultCh:
		if result.Err != nil {
			return nil, result.Err
		}
		chapters, ok := result.Val.([]sqlcgen.Chapter)
		if !ok {
			return nil, fmt.Errorf("chapter sync returned an unexpected result")
		}
		return chapters, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// EnsureChapters keeps the previous fast/best-effort behavior for resolvers that
// only need already-stored rows. Its work is now coalesced with SyncChapters.
func (s *Syncer) EnsureChapters(ctx context.Context, sc *sandbox.SupervisedClient, id int64) ([]sqlcgen.Chapter, error) {
	m, err := s.q.GetMedia(ctx, id)
	if err != nil {
		return nil, err
	}
	if m.ChaptersSyncedAt.Valid || !m.ExtensionID.Valid {
		return s.q.ListChaptersByMedia(ctx, id)
	}

	resultCh := s.beginChapterSync(id, func() ([]sqlcgen.Chapter, error) {
		c, err := sc.Ensure(context.Background())
		if err != nil {
			return nil, fmt.Errorf("sandbox unavailable: %w", err)
		}
		// Preserve the original best-effort background semantics: leaving the
		// requesting page must not cancel a shared automatic inventory refresh.
		return s.syncChapters(context.Background(), c, id)
	})
	select {
	case result := <-resultCh:
		if result.Err != nil {
			log.Printf("sync chapters media %d: %v", id, result.Err)
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(hydrateWait):
	}
	return s.q.ListChaptersByMedia(ctx, id)
}

// SyncChapters is the foreground variant: it joins an already-running ensure or
// starts a sync and waits for its result so callers receive source failures.
func (s *Syncer) SyncChapters(ctx context.Context, c *sandbox.Client, libraryEntryID int64) ([]sqlcgen.Chapter, error) {
	return s.waitChapterSync(ctx, s.beginChapterSync(libraryEntryID, func() ([]sqlcgen.Chapter, error) {
		return s.syncChapters(ctx, c, libraryEntryID)
	}))
}

// syncChapters performs the database/source work after beginChapterSync has
// acquired the per-media singleflight slot.
func (s *Syncer) syncChapters(ctx context.Context, c *sandbox.Client, libraryEntryID int64) ([]sqlcgen.Chapter, error) {
	sources, err := s.q.ListMediaSources(ctx, libraryEntryID)
	if err != nil {
		return nil, fmt.Errorf("list sources of media %d: %w", libraryEntryID, err)
	}
	if len(sources) == 0 || sources[0].Kind != "extension" || !sources[0].ExtensionID.Valid {
		return nil, fmt.Errorf("media %d has no extension (extension was removed)", libraryEntryID)
	}
	if err := s.syncSourceChapters(ctx, c, sources[0]); err != nil {
		return nil, err
	}
	if err := s.q.MarkChaptersSynced(ctx, libraryEntryID); err != nil {
		log.Printf("sync: marking chapters synced for media %d failed: %v", libraryEntryID, err)
	}
	return s.q.ListChaptersByMedia(ctx, libraryEntryID)
}

// chapterUnread holds for chapter c when no copy of its number, from any scanlator, is read; matches CountUnreadChaptersByMediaIDs.
const chapterUnread = `NOT EXISTS (
	SELECT 1 FROM chapters r JOIN reading_progress rp ON rp.chapter_id = r.id AND rp.completed = TRUE
	WHERE r.media_id = c.media_id AND r.source_id = c.source_id AND (r.id = c.id OR (c.number > 0 AND r.number = c.number)))`

type LibraryQuery struct {
	ContentType    string
	InLibrary      *bool
	UnreadOnly     bool
	DownloadedOnly bool
	BookmarkedOnly bool
	TagIDs         []int64
	GenreIDs       []int64
	FolderID       *int64
	Search         string
	SortBy         string
	Ascending      bool
	Limit          int
	Offset         int
}

func (s *Syncer) QueryLibrary(ctx context.Context, q LibraryQuery) ([]sqlcgen.Medium, int, error) {
	started := time.Now()
	var countDuration, idPageDuration, hydrateDuration time.Duration
	status := "success"
	selectedIDs, returnedRows := 0, 0
	totalRows, filterCount := 0, 0
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	sortBy := q.SortBy
	if sortBy == "" {
		sortBy = "added_at"
	}
	defer func() {
		elapsed := time.Since(started)
		if elapsed < 250*time.Millisecond && countDuration < 100*time.Millisecond &&
			idPageDuration < 100*time.Millisecond && hydrateDuration < 100*time.Millisecond {
			return
		}
		log.Printf("library_sql_perf status=%s total_ms=%d count_ms=%d id_page_ms=%d hydrate_ms=%d total=%d selected=%d returned=%d offset=%d limit=%d sort=%s filters=%d",
			status, elapsed.Milliseconds(), countDuration.Milliseconds(), idPageDuration.Milliseconds(),
			hydrateDuration.Milliseconds(), totalRows, selectedIDs, returnedRows, q.Offset, limit, sortBy, filterCount)
	}()

	var where []string
	var args []interface{}

	switch {
	case q.InLibrary != nil && *q.InLibrary:
		where = append(where, "m.added_at IS NOT NULL")
	case q.InLibrary != nil && !*q.InLibrary:
		where = append(where, "m.added_at IS NULL")
	}
	if q.ContentType != "" {
		where = append(where, "m.content_type = ?")
		args = append(args, q.ContentType)
	}
	if q.Search != "" {
		// Any name the title goes by matches, in any script, ignoring accents and punctuation.
		cond := "m.title LIKE '%' || ? || '%'"
		args = append(args, q.Search)
		if n := titlematch.Normalize(q.Search); n != "" {
			cond = "(" + cond + " OR EXISTS (SELECT 1 FROM media_titles t WHERE t.media_id = m.id AND t.normalized LIKE '%' || ? || '%'))"
			args = append(args, n)
		}
		where = append(where, cond)
	}
	if q.FolderID != nil {
		where = append(where, "m.id IN (SELECT media_id FROM media_folders WHERE folder_id = ?)")
		args = append(args, *q.FolderID)
	}
	if len(q.TagIDs) > 0 {
		ph := strings.TrimSuffix(strings.Repeat("?,", len(q.TagIDs)), ",")
		where = append(where, "m.id IN (SELECT media_id FROM media_tags WHERE tag_id IN ("+ph+
			") GROUP BY media_id HAVING COUNT(DISTINCT tag_id) = ?)")
		for _, id := range q.TagIDs {
			args = append(args, id)
		}
		args = append(args, len(q.TagIDs))
	}
	if len(q.GenreIDs) > 0 {
		ph := strings.TrimSuffix(strings.Repeat("?,", len(q.GenreIDs)), ",")
		where = append(where, "m.id IN (SELECT media_id FROM media_genres WHERE genre_id IN ("+ph+
			") GROUP BY media_id HAVING COUNT(DISTINCT genre_id) = ?)")
		for _, id := range q.GenreIDs {
			args = append(args, id)
		}
		args = append(args, len(q.GenreIDs))
	}
	if q.UnreadOnly {
		where = append(where, `EXISTS (
			SELECT 1 FROM chapters c
			WHERE c.media_id = m.id AND c.source_id IN (SELECT source_id FROM active_sources) AND `+chapterUnread+`)`)
	}
	if q.BookmarkedOnly {
		where = append(where, `EXISTS (SELECT 1 FROM chapters c WHERE c.media_id = m.id AND c.bookmarked)`)
	}
	if q.DownloadedOnly {
		where = append(where, `EXISTS (
			SELECT 1 FROM downloads d JOIN chapters c ON c.id = d.chapter_id
			WHERE c.media_id = m.id AND d.status = 'done')`)
	}

	filterCount = len(where)
	whereSQL := ""
	if len(where) > 0 {
		whereSQL = " WHERE " + strings.Join(where, " AND ")
	}

	dir := "DESC"
	if q.Ascending {
		dir = "ASC"
	}
	var orderJoin, orderSQL string
	switch q.SortBy {
	case "title":
		orderSQL = "ORDER BY m.title COLLATE NOCASE " + dir
	case "last_read_at":
		orderJoin = "LEFT JOIN (SELECT media_id, MAX(updated_at) v FROM reading_progress GROUP BY media_id) rp ON rp.media_id = m.id"
		orderSQL = "ORDER BY rp.v " + dir
	case "latest_chapter_at":
		orderJoin = "LEFT JOIN (SELECT media_id, MAX(uploaded_at) v FROM chapters WHERE source_id IN (SELECT source_id FROM active_sources) GROUP BY media_id) ch ON ch.media_id = m.id"
		orderSQL = "ORDER BY ch.v " + dir
	case "unread_count":
		orderJoin = `LEFT JOIN (
			SELECT c.media_id, COUNT(DISTINCT CASE WHEN c.number > 0 THEN c.number ELSE -c.id END) v FROM chapters c
			WHERE c.source_id IN (SELECT source_id FROM active_sources) AND ` + chapterUnread + `
			GROUP BY c.media_id) uc ON uc.media_id = m.id`
		orderSQL = "ORDER BY uc.v " + dir
	default:
		orderSQL = "ORDER BY m.added_at " + dir
	}
	// Ties break by id so offset paging returns every title once.
	orderSQL += ", m.id " + dir

	countStarted := time.Now()
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM media m"+whereSQL, args...).Scan(&totalRows); err != nil {
		countDuration = time.Since(countStarted)
		status = "count_error"
		return nil, 0, fmt.Errorf("count library: %w", err)
	}
	countDuration = time.Since(countStarted)

	pageArgs := append(append([]interface{}{}, args...), limit, q.Offset)
	idSQL := "SELECT m.id FROM media m " + orderJoin + whereSQL + " " + orderSQL + " LIMIT ? OFFSET ?"
	idPageStarted := time.Now()
	rows, err := s.db.QueryContext(ctx, idSQL, pageArgs...)
	if err != nil {
		idPageDuration = time.Since(idPageStarted)
		status = "id_page_error"
		return nil, 0, fmt.Errorf("query library: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			idPageDuration = time.Since(idPageStarted)
			status = "id_scan_error"
			return nil, 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		idPageDuration = time.Since(idPageStarted)
		status = "id_iter_error"
		return nil, 0, err
	}
	idPageDuration = time.Since(idPageStarted)
	selectedIDs = len(ids)
	if len(ids) == 0 {
		status = "empty"
		return nil, totalRows, nil
	}

	hydrateStarted := time.Now()
	fetched, err := s.q.ListMediaByIDs(ctx, ids)
	if err != nil {
		hydrateDuration = time.Since(hydrateStarted)
		status = "hydrate_error"
		return nil, 0, fmt.Errorf("hydrate library page: %w", err)
	}
	hydrateDuration = time.Since(hydrateStarted)
	byID := make(map[int64]sqlcgen.Medium, len(fetched))
	for _, m := range fetched {
		byID[m.ID] = m
	}
	ordered := make([]sqlcgen.Medium, 0, len(ids))
	for _, id := range ids {
		if m, ok := byID[id]; ok {
			ordered = append(ordered, m)
		}
	}
	returnedRows = len(ordered)
	return ordered, totalRows, nil
}

type chapterSummary struct {
	SourceID  string
	Name      string
	Number    float64
	UploadTS  int64
	Scanlator string
}

func (s *Syncer) BackfillChapterNumbers(ctx context.Context) (int, error) {
	rows, err := s.q.ListChaptersMissingNumber(ctx)
	if err != nil {
		return 0, err
	}
	fixed := 0
	for _, r := range rows {
		if !r.Title.Valid {
			continue
		}
		n := chapternum.FromTitle(r.Title.String)
		if n <= 0 {
			continue
		}
		if err := s.q.SetChapterNumber(ctx, sqlcgen.SetChapterNumberParams{
			Number: sql.NullFloat64{Float64: n, Valid: true},
			ID:     r.ID,
		}); err != nil {
			return fixed, err
		}
		fixed++
	}
	return fixed, nil
}

func (s *Syncer) fetchChapterSummaries(ctx context.Context, c *sandbox.Client, extensionRuntimeID, contentType, sourceEntryID string) ([]chapterSummary, error) {
	var summaries []chapterSummary
	switch contentType {
	case "anime":
		list, err := c.GetEpisodes(ctx, extensionRuntimeID, sourceEntryID)
		if err != nil {
			return nil, fmt.Errorf("get episodes for %s/%s: %w", extensionRuntimeID, sourceEntryID, err)
		}
		for _, e := range list.Episodes {
			summaries = append(summaries, chapterSummary{
				SourceID: e.SourceEpisodeId, Name: e.Name, Number: e.Number,
				UploadTS: e.UploadTimestamp, Scanlator: e.Scanlator,
			})
		}
	default:
		list, err := c.GetChapters(ctx, extensionRuntimeID, sourceEntryID)
		if err != nil {
			return nil, fmt.Errorf("get chapters for %s/%s: %w", extensionRuntimeID, sourceEntryID, err)
		}
		for _, ch := range list.Chapters {
			summaries = append(summaries, chapterSummary{
				SourceID: ch.SourceChapterId, Name: ch.Name, Number: ch.Number,
				UploadTS: ch.UploadTimestamp, Scanlator: ch.Scanlator,
			})
		}
	}

	return normalizeChapterSummaries(summaries), nil
}

// Resolve chapter numbers from their titles before inferring the source order.
// Some extensions omit the numeric field even though their chapter titles contain
// a reliable number; ordering the raw summaries first can reverse those lists
// using only the fallback convention.
func normalizeChapterSummaries(summaries []chapterSummary) []chapterSummary {
	for i := range summaries {
		summaries[i].Number = chapternum.Resolve(summaries[i].Number, summaries[i].Name)
	}
	if chaptersAreNewestFirst(summaries) {
		for i, j := 0, len(summaries)-1; i < j; i, j = i+1, j-1 {
			summaries[i], summaries[j] = summaries[j], summaries[i]
		}
	}
	return summaries
}

func chaptersAreNewestFirst(s []chapterSummary) bool {
	if len(s) < 2 {
		return false
	}
	asc, desc := 0, 0
	prev, havePrev := 0.0, false
	for _, c := range s {
		if c.Number <= 0 {
			continue
		}
		if havePrev {
			switch {
			case c.Number > prev:
				asc++
			case c.Number < prev:
				desc++
			}
		}
		prev, havePrev = c.Number, true
	}
	if asc != desc {
		return desc > asc
	}
	if a, b := s[0].UploadTS, s[len(s)-1].UploadTS; a > 0 && b > 0 && a != b {
		return a > b
	}
	return true
}

const chapterUpsertBatchSize = 80 // 80 rows × 8 bound parameters = 640, below SQLite's conservative 999-variable limit.

// upsertChapterSummaries writes a source inventory in bounded multi-row statements.
// Existing rows keep their IDs and user state; only source-owned metadata is updated.
func upsertChapterSummaries(ctx context.Context, tx *sql.Tx, src sqlcgen.MediaSource, summaries []chapterSummary) error {
	for start := 0; start < len(summaries); start += chapterUpsertBatchSize {
		end := start + chapterUpsertBatchSize
		if end > len(summaries) {
			end = len(summaries)
		}
		batch := summaries[start:end]

		var query strings.Builder
		query.WriteString(`INSERT INTO chapters
			(media_id, source_id, external_id, title, number, uploaded_at, source_order, scanlator, first_seen_at)
			VALUES `)
		args := make([]any, 0, len(batch)*8)
		for i, summary := range batch {
			if i > 0 {
				query.WriteString(",")
			}
			query.WriteString("(?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)")

			var uploadedAt sql.NullInt64
			if summary.UploadTS > 0 {
				uploadedAt = sql.NullInt64{Int64: summary.UploadTS / 1000, Valid: true}
			}
			args = append(args,
				src.MediaID,
				src.ID,
				summary.SourceID,
				sql.NullString{String: summary.Name, Valid: summary.Name != ""},
				sql.NullFloat64{Float64: summary.Number, Valid: true},
				uploadedAt,
				sql.NullInt64{Int64: int64(start + i), Valid: true},
				summary.Scanlator,
			)
		}
		query.WriteString(` ON CONFLICT(source_id, external_id) DO UPDATE SET
			title = excluded.title,
			number = excluded.number,
			uploaded_at = excluded.uploaded_at,
			source_order = excluded.source_order,
			scanlator = excluded.scanlator`)

		if _, err := tx.ExecContext(ctx, query.String(), args...); err != nil {
			return fmt.Errorf("upsert chapter batch %d-%d for source %d: %w", start, end, src.ID, err)
		}
	}
	return nil
}

func (s *Syncer) syncSourceChapters(ctx context.Context, c *sandbox.Client, src sqlcgen.MediaSource) error {
	ext, err := s.q.GetExtension(ctx, src.ExtensionID.Int64)
	if err != nil {
		return fmt.Errorf("get extension %d: %w", src.ExtensionID.Int64, err)
	}
	sourceID := ext.SourceID
	if src.LegacySourceID.Valid {
		sourceID = src.LegacySourceID.Int64
	}
	summaries, err := s.fetchChapterSummaries(ctx, c, RuntimeExtensionIDForExtension(ext, sourceID), ext.ContentType, src.ExternalID)
	if err != nil {
		return err
	}
	txStarted := time.Now()
	var beginDuration, bodyDuration, commitDuration time.Duration
	var bodyStarted time.Time
	status := "begin_error"
	defer func() {
		if !bodyStarted.IsZero() && bodyDuration == 0 {
			bodyDuration = time.Since(bodyStarted)
		}
		total := time.Since(txStarted)
		if status != "success" || total >= 100*time.Millisecond ||
			beginDuration >= 50*time.Millisecond || bodyDuration >= 100*time.Millisecond ||
			commitDuration >= 50*time.Millisecond {
			log.Printf("sqlite_tx_perf subsystem=sync operation=syncSourceChapters source_id=%d summaries=%d status=%s begin_ms=%d body_ms=%d commit_ms=%d total_ms=%d",
				src.ID, len(summaries), status, beginDuration.Milliseconds(), bodyDuration.Milliseconds(),
				commitDuration.Milliseconds(), total.Milliseconds())
		}
	}()
	beginStarted := time.Now()
	tx, err := s.db.BeginTx(ctx, nil)
	beginDuration = time.Since(beginStarted)
	if err != nil {
		return fmt.Errorf("begin chapter sync tx: %w", err)
	}
	defer tx.Rollback()
	status = "body_error"
	qtx := s.q.WithTx(tx)
	bodyStarted = time.Now()

	existing, err := qtx.ListChaptersBySource(ctx, src.ID)
	if err != nil {
		return fmt.Errorf("list chapters of source %d: %w", src.ID, err)
	}

	if err := upsertChapterSummaries(ctx, tx, src, summaries); err != nil {
		return err
	}

	// Re-read once after the batched upserts so pruning receives only rows present
	// in the remote response, not stale rows that are still awaiting reconciliation.
	allAfter, err := qtx.ListChaptersBySource(ctx, src.ID)
	if err != nil {
		return fmt.Errorf("read upserted chapters of source %d: %w", src.ID, err)
	}
	byExternalID := make(map[string]sqlcgen.Chapter, len(allAfter))
	for _, chapter := range allAfter {
		byExternalID[chapter.ExternalID] = chapter
	}
	chapters := make([]sqlcgen.Chapter, 0, len(summaries))
	for _, summary := range summaries {
		chapter, ok := byExternalID[summary.SourceID]
		if !ok {
			return fmt.Errorf("upserted chapter %q missing from source %d after write", summary.SourceID, src.ID)
		}
		chapters = append(chapters, chapter)
	}

	switch {
	case len(existing) == 0:
		// A source's first chapter list is its backlog, not new releases.
		if err := qtx.ClearChapterFirstSeen(ctx, src.ID); err != nil {
			return fmt.Errorf("clear first-seen of source %d: %w", src.ID, err)
		}
	case len(chapters) > 0:
		if err := pruneStaleChapters(ctx, qtx, existing, chapters); err != nil {
			return err
		}
	}
	if err := qtx.MarkMediaSourceChaptersSynced(ctx, src.ID); err != nil {
		return err
	}
	bodyDuration = time.Since(bodyStarted)
	commitStarted := time.Now()
	err = tx.Commit()
	commitDuration = time.Since(commitStarted)
	if err != nil {
		status = "commit_error"
		return err
	}
	status = "success"
	return nil
}

// RecordProgress also reports whether this call is the one that finished the chapter, so callers react once.
func (s *Syncer) RecordProgress(ctx context.Context, libraryEntryID, chapterID int64, progress float64, completed bool, positionSeconds, durationSeconds *float64) (sqlcgen.ReadingProgress, bool, error) {
	// The check and the write share a transaction, so two completions arriving together count once.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return sqlcgen.ReadingProgress{}, false, err
	}
	defer tx.Rollback()
	q := s.q.WithTx(tx)
	wasDone := false
	if completed {
		prev, err := q.ListReadingProgressByChapterIDs(ctx, []int64{chapterID})
		if err != nil {
			return sqlcgen.ReadingProgress{}, false, err
		}
		for _, p := range prev {
			wasDone = wasDone || (p.MediaID == libraryEntryID && p.Completed)
		}
	}
	params := sqlcgen.RecordReadingProgressParams{
		MediaID:   libraryEntryID,
		ChapterID: chapterID,
		Progress:  progress,
		Completed: completed,
	}
	if positionSeconds != nil {
		params.PositionSeconds = sql.NullFloat64{Float64: *positionSeconds, Valid: true}
	}
	if durationSeconds != nil {
		params.DurationSeconds = sql.NullFloat64{Float64: *durationSeconds, Valid: true}
	}
	prog, err := q.RecordReadingProgress(ctx, params)
	if err != nil {
		return sqlcgen.ReadingProgress{}, false, err
	}
	return prog, completed && !wasDone, tx.Commit()
}

func (s *Syncer) MarkChapterRead(ctx context.Context, libraryEntryID, chapterID int64) (sqlcgen.ReadingProgress, bool, error) {
	return s.RecordProgress(ctx, libraryEntryID, chapterID, 1.0, true, nil, nil)
}

// replaceGenres swaps a title's genres in one transaction, so a failure never leaves it with none.
func (s *Syncer) replaceGenres(ctx context.Context, mediaID int64, genres []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q := s.q.WithTx(tx)
	if err := q.ClearGenresForMedia(ctx, mediaID); err != nil {
		return fmt.Errorf("clear genres for media %d: %w", mediaID, err)
	}
	for _, name := range genres {
		genre, err := q.CreateGenre(ctx, name)
		if err != nil {
			return fmt.Errorf("create genre %q: %w", name, err)
		}
		if err := q.AddGenreToMedia(ctx, sqlcgen.AddGenreToMediaParams{MediaID: mediaID, GenreID: genre.ID}); err != nil {
			return fmt.Errorf("add genre %q to media %d: %w", name, mediaID, err)
		}
	}
	return tx.Commit()
}

// PruneBrowsed deletes titles that were only ever browsed, with their cached covers, so browsing doesn't grow the database for good.
func (s *Syncer) PruneBrowsed(ctx context.Context) (int, error) {
	total := 0
	for {
		ids, err := s.q.PruneBrowsedMedia(ctx)
		if err != nil {
			return total, err
		}
		for _, id := range ids {
			for _, pattern := range []string{"%d.*", "%d-original.*"} {
				matches, _ := filepath.Glob(filepath.Join(s.mediaDir, "covers", fmt.Sprintf(pattern, id)))
				for _, p := range matches {
					_ = os.Remove(p)
				}
			}
		}
		total += len(ids)
		if len(ids) == 0 || ctx.Err() != nil {
			return total, nil
		}
	}
}
