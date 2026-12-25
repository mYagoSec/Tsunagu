package localsource

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"tsunagu/backend/internal/anilistrl"
	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/titles"
)

type Enricher interface {
	AutoEnrich(ctx context.Context, mediaID int64) error
}

type Scanner struct {
	q        *sqlcgen.Queries
	db       *sql.DB // for transactions; see SetDB
	mediaDir string
	enricher Enricher

	dirMu    sync.RWMutex
	localDir string // overrides the default {mediaDir}/local when set; see SetLocalDir
}

func New(q *sqlcgen.Queries, mediaDir string) *Scanner {
	return &Scanner{q: q, mediaDir: mediaDir}
}

func (s *Scanner) SetEnricher(e Enricher) { s.enricher = e }

func (s *Scanner) SetDB(db *sql.DB) { s.db = db }

func (s *Scanner) inTx(ctx context.Context, res *Result, fn func(*sqlcgen.Queries) error) error {
	if s.db == nil {
		bodyStarted := time.Now()
		err := fn(s.q)
		res.TransactionBodyDuration += time.Since(bodyStarted)
		return err
	}

	beginStarted := time.Now()
	tx, err := s.db.BeginTx(ctx, nil)
	res.TransactionBeginDuration += time.Since(beginStarted)
	if err != nil {
		return err
	}

	bodyStarted := time.Now()
	err = fn(s.q.WithTx(tx))
	res.TransactionBodyDuration += time.Since(bodyStarted)
	if err != nil {
		_ = tx.Rollback()
		return err
	}

	commitStarted := time.Now()
	err = tx.Commit()
	res.TransactionCommitDuration += time.Since(commitStarted)
	return err
}

// chapterWriter writes one local title's chapter rows.
type chapterWriter struct {
	q          *sqlcgen.Queries
	mediaID    int64
	sourceID   int64
	externalID string
}

func (s *Scanner) LocalDir() string {
	s.dirMu.RLock()
	defer s.dirMu.RUnlock()
	if s.localDir != "" {
		return s.localDir
	}
	return filepath.Join(s.mediaDir, "local")
}

func (s *Scanner) SetLocalDir(dir string) {
	s.dirMu.Lock()
	s.localDir = strings.TrimSpace(dir)
	s.dirMu.Unlock()
}

type Result struct {
	MediaTouched           int `json:"mediaTouched"`
	ChaptersAdded          int `json:"chaptersAdded"`
	FilesLinked            int `json:"filesLinked"`
	RowsPruned             int `json:"rowsPruned"`
	TitlesChecked          int `json:"titlesChecked"`
	TitlesSkippedUnchanged int `json:"titlesSkippedUnchanged"`
	ChapterEntriesChecked  int `json:"chapterEntriesChecked"`

	// Diagnostic counters and timings are internal and intentionally excluded from JSON.
	PruneStampPathsChecked int `json:"-"`
	PruneStampPathsDeleted int `json:"-"`
	PruneMangaRowsChecked  int `json:"-"`
	PruneNovelRowsChecked  int `json:"-"`
	PruneEpisodeRowsChecked int `json:"-"`

	IngestDuration                 time.Duration `json:"-"`
	PruneDuration                  time.Duration `json:"-"`
	TitleStampDuration             time.Duration `json:"-"`
	ChapterIngestDuration          time.Duration `json:"-"`
	TransactionBeginDuration       time.Duration `json:"-"`
	TransactionBodyDuration        time.Duration `json:"-"`
	TransactionCommitDuration      time.Duration `json:"-"`
	PruneDatabaseReadDuration      time.Duration `json:"-"`
	PruneFilesystemCheckDuration   time.Duration `json:"-"`
	PruneDatabaseWriteDuration     time.Duration `json:"-"`
}

var dirKind = map[string]string{
	"manga":  "manga",
	"anime":  "anime",
	"novels": "novel",
	"novel":  "novel",
}

func ParseLocalExternalID(externalID string) (contentType string, ok bool) {
	rest, found := strings.CutPrefix(externalID, "local:")
	if !found {
		return "", false
	}
	seg, _, _ := strings.Cut(rest, "/")
	ct, ok := dirKind[strings.ToLower(seg)]
	return ct, ok
}

var imageExts = map[string]bool{
	".webp": true, ".jpg": true, ".jpeg": true, ".png": true,
	".gif": true, ".avif": true, ".bmp": true,
}
var textExts = map[string]bool{
	".txt": true, ".html": true, ".htm": true, ".xhtml": true, ".md": true,
}
var bookExts = map[string]bool{
	".epub": true,
	".docx": true,
}
var videoExts = map[string]bool{
	".mp4": true, ".mkv": true, ".webm": true, ".m4v": true, ".avi": true, ".mov": true,
}
var archiveExts = map[string]bool{
	".cbz": true, ".zip": true, ".cbr": true, ".rar": true,
	".cb7": true, ".7z": true, ".cbt": true, ".tar": true, ".pdf": true,
}

func (s *Scanner) Scan(ctx context.Context) (res Result, err error) {
	started := time.Now()
	defer func() {
		elapsed := time.Since(started)
		if err == nil && elapsed < 100*time.Millisecond {
			return
		}
		status := "success"
		if err != nil {
			status = "error"
		}
		log.Printf("local_source_scan_perf status=%s duration_ms=%d titles_checked=%d titles_skipped_unchanged=%d chapter_entries_checked=%d media_touched=%d chapters_added=%d files_linked=%d rows_pruned=%d ingest_ms=%d prune_ms=%d title_stamp_ms=%d chapter_ingest_ms=%d tx_begin_ms=%d tx_body_ms=%d tx_commit_ms=%d prune_stamp_paths=%d prune_stamp_deleted=%d prune_manga_rows=%d prune_novel_rows=%d prune_episode_rows=%d prune_db_read_ms=%d prune_fs_check_ms=%d prune_db_write_ms=%d",
			status, elapsed.Milliseconds(), res.TitlesChecked, res.TitlesSkippedUnchanged,
			res.ChapterEntriesChecked, res.MediaTouched, res.ChaptersAdded, res.FilesLinked, res.RowsPruned,
			res.IngestDuration.Milliseconds(), res.PruneDuration.Milliseconds(), res.TitleStampDuration.Milliseconds(),
			res.ChapterIngestDuration.Milliseconds(), res.TransactionBeginDuration.Milliseconds(),
			res.TransactionBodyDuration.Milliseconds(), res.TransactionCommitDuration.Milliseconds(),
			res.PruneStampPathsChecked, res.PruneStampPathsDeleted, res.PruneMangaRowsChecked,
			res.PruneNovelRowsChecked, res.PruneEpisodeRowsChecked, res.PruneDatabaseReadDuration.Milliseconds(),
			res.PruneFilesystemCheckDuration.Milliseconds(), res.PruneDatabaseWriteDuration.Milliseconds())
	}()

	ingestStarted := time.Now()
	root := s.LocalDir()
	if fi, err := os.Stat(root); err == nil && fi.IsDir() {
		kinds, _ := os.ReadDir(root)
		for _, kd := range kinds {
			if !kd.IsDir() {
				continue
			}
			ct, ok := dirKind[strings.ToLower(kd.Name())]
			if !ok {
				log.Printf("local source: skipping %q — top-level folder must be named manga, anime, or novels", kd.Name())
				continue
			}
			if err := s.ingestKind(ctx, filepath.Join(root, kd.Name()), kd.Name(), ct, &res); err != nil {
				res.IngestDuration = time.Since(ingestStarted)
				return res, err
			}
		}
	}
	res.IngestDuration = time.Since(ingestStarted)

	pruneStarted := time.Now()
	pruned, err := s.prune(ctx, &res)
	res.PruneDuration = time.Since(pruneStarted)
	if err != nil {
		return res, err
	}
	res.RowsPruned = pruned
	return res, nil
}

func (s *Scanner) ingestKind(ctx context.Context, kindDir, kindSegment, ct string, res *Result) error {
	dirs, err := os.ReadDir(kindDir)
	if err != nil {
		return err
	}
	for _, td := range dirs {
		if !td.IsDir() {
			continue
		}
		res.TitlesChecked++
		title := td.Name()
		titleDir := filepath.Join(kindDir, title)
		externalID := "local:" + strings.ToLower(kindSegment) + "/" + title

		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Read the title directory once for both its cover and chapter entries.
		// Previously findCover performed up to five separate Stat calls before
		// this ReadDir, including when no cover existed.
		entries, readErr := os.ReadDir(titleDir)
		cover := findCoverFromEntries(titleDir, entries)
		if readErr != nil {
			// Preserve the previous cover lookup behavior if directory enumeration
			// fails; chapter enumeration below still behaves as an empty result.
			cover = findCover(titleDir)
		}

		media, err := s.upsertMedia(ctx, externalID, ct, title, cover)
		if err != nil {
			log.Printf("local source: skipping %q: %v", title, err)
			continue
		}
		src, err := titles.EnsureLocalSource(ctx, s.q, media)
		if err != nil {
			log.Printf("local source: skipping %q: %v", title, err)
			continue
		}
		res.MediaTouched++

		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if e.IsDir() {
				names = append(names, e.Name())
				continue
			}
			if ct == "manga" && archiveExts[strings.ToLower(filepath.Ext(e.Name()))] {
				names = append(names, e.Name())
				continue
			}
			if ct == "novel" && bookExts[strings.ToLower(filepath.Ext(e.Name()))] {
				names = append(names, e.Name())
				continue
			}
			if isCoverFilename(e.Name()) {
				continue
			}
			log.Printf("local source: skipping %q in %q — loose files aren't chapters; put them in a chapter subfolder"+
				" or, for manga, a .cbz/.zip file", e.Name(), titleDir)
		}
		sort.Sort(naturalSort(names))
		res.ChapterEntriesChecked += len(names)

		stampStarted := time.Now()
		stamp := titleStamp(titleDir, names)
		res.TitleStampDuration += time.Since(stampStarted)
		if prev, err := s.q.GetLocalTitleStamp(ctx, titleDir); err == nil && stamp != "" && prev == stamp {
			res.TitlesSkippedUnchanged++
			continue
		}
		failed := false
		for idx, chapName := range names {
			chapPath := filepath.Join(titleDir, chapName)
			var (
				created bool
				linked  int
				err     error
			)
			ext := strings.ToLower(filepath.Ext(chapName))
			// One transaction per chapter: a bad file rolls back only itself and the scan goes on.
			chapterStarted := time.Now()
			err = s.inTx(ctx, res, func(q *sqlcgen.Queries) error {
				w := chapterWriter{q: q, mediaID: media.ID, sourceID: src.ID, externalID: externalID}
				var err error
				switch {
				case ct == "manga" && archiveExts[ext]:
					name := strings.TrimSuffix(chapName, filepath.Ext(chapName))
					created, linked, err = w.ingestArchiveChapter(ctx, name, chapPath, idx)
				case ct == "novel" && ext == ".epub":
					created, linked, err = w.ingestEpubBook(ctx, chapPath, idx)
				case ct == "novel" && ext == ".docx":
					created, linked, err = w.ingestDocxBook(ctx, chapPath, idx)
				default:
					created, linked, err = w.ingestChapter(ctx, ct, chapName, chapPath, idx)
				}
				return err
			})
			res.ChapterIngestDuration += time.Since(chapterStarted)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				log.Printf("local source: skipping chapter %q/%q: %v", title, chapName, err)
				failed = true
				continue
			}
			if created {
				res.ChaptersAdded++
			}
			res.FilesLinked += linked
		}
		// A title with a failed chapter keeps no stamp, so the next scan tries it again.
		if !failed && stamp != "" {
			if err := s.q.SetLocalTitleStamp(ctx, sqlcgen.SetLocalTitleStampParams{Path: titleDir, MediaID: media.ID, Stamp: stamp}); err != nil {
				log.Printf("local source: recording scan of %q: %v", title, err)
			}
		}
	}
	return nil
}

func (w chapterWriter) upsertChapterRow(ctx context.Context, chapName string, idx int) (sqlcgen.Chapter, bool, error) {
	return w.upsertChapterRowNamed(ctx, chapName, chapName, idx)
}

func (w chapterWriter) upsertChapterRowNamed(ctx context.Context, key, title string, idx int) (sqlcgen.Chapter, bool, error) {
	chExternalID := w.externalID + "/" + key
	_, getErr := w.q.GetChapterBySourceAndExternalID(ctx, sqlcgen.GetChapterBySourceAndExternalIDParams{
		SourceID:   w.sourceID,
		ExternalID: chExternalID,
	})
	created := getErr == sql.ErrNoRows

	num := parseLeadingNumber(key)
	if num < 0 {
		num = float64(idx + 1)
	}
	ch, err := w.q.CreateChapter(ctx, sqlcgen.CreateChapterParams{
		MediaID:     w.mediaID,
		SourceID:    w.sourceID,
		ExternalID:  chExternalID,
		Title:       sql.NullString{String: title, Valid: true},
		Number:      sql.NullFloat64{Float64: num, Valid: true},
		SourceOrder: sql.NullInt64{Int64: int64(idx), Valid: true},
	})
	return ch, created, err
}

func (w chapterWriter) ingestArchiveChapter(ctx context.Context, chapName, archivePath string, idx int) (created bool, linked int, err error) {
	names, err := listArchiveImageNames(archivePath)
	if err != nil {
		return false, 0, err
	}
	sort.Sort(naturalSort(names))

	ch, created, err := w.upsertChapterRow(ctx, chapName, idx)
	if err != nil {
		return created, 0, err
	}

	if err := w.q.DeleteMangaPages(ctx, ch.ID); err != nil {
		return created, 0, err
	}
	page := 0
	for _, name := range names {
		page++
		if err := w.q.UpsertMangaPage(ctx, sqlcgen.UpsertMangaPageParams{
			ChapterID:  ch.ID,
			PageNumber: int64(page),
			LocalPath:  sql.NullString{String: ZipPagePath(archivePath, name), Valid: true},
		}); err != nil {
			return created, linked, err
		}
		linked++
	}
	return created, linked, nil
}

func (w chapterWriter) ingestEpubBook(ctx context.Context, epubPath string, startIdx int) (created bool, linked int, err error) {
	chapters, err := ParseEpubSpine(epubPath)
	if err != nil {
		return false, 0, err
	}
	for i, c := range chapters {
		ch, chCreated, err := w.upsertChapterRowNamed(ctx, c.EntryPath, c.Title, startIdx+i)
		if err != nil {
			return created, linked, err
		}
		if chCreated {
			created = true
		}
		if err := w.q.UpsertNovelChapterContent(ctx, sqlcgen.UpsertNovelChapterContentParams{
			ChapterID: ch.ID,
			LocalPath: sql.NullString{String: ZipPagePath(epubPath, c.EntryPath), Valid: true},
		}); err != nil {
			return created, linked, err
		}
		linked++
	}
	return created, linked, nil
}

func (w chapterWriter) ingestDocxBook(ctx context.Context, docxPath string, idx int) (created bool, linked int, err error) {
	key := filepath.Base(docxPath)
	title := strings.TrimSuffix(key, filepath.Ext(key))
	ch, created, err := w.upsertChapterRowNamed(ctx, key, title, idx)
	if err != nil {
		return created, 0, err
	}
	if err := w.q.UpsertNovelChapterContent(ctx, sqlcgen.UpsertNovelChapterContentParams{
		ChapterID: ch.ID,
		LocalPath: sql.NullString{String: DocxBookPath(docxPath), Valid: true},
	}); err != nil {
		return created, 0, err
	}
	return created, 1, nil
}

func (w chapterWriter) ingestChapter(ctx context.Context, ct, chapName, chapDir string, idx int) (created bool, linked int, err error) {
	entries, err := os.ReadDir(chapDir)
	if err != nil {
		return false, 0, err
	}
	files := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			files = append(files, e.Name())
		}
	}
	sort.Sort(naturalSort(files))

	ch, created, err := w.upsertChapterRow(ctx, chapName, idx)
	if err != nil {
		return created, 0, err
	}

	switch ct {
	case "manga":

		if err := w.q.DeleteMangaPages(ctx, ch.ID); err != nil {
			return created, 0, err
		}
		page := 0
		for _, f := range files {
			if !imageExts[strings.ToLower(filepath.Ext(f))] {
				continue
			}
			page++
			if err := w.q.UpsertMangaPage(ctx, sqlcgen.UpsertMangaPageParams{
				ChapterID:  ch.ID,
				PageNumber: int64(page),
				LocalPath:  sql.NullString{String: filepath.Join(chapDir, f), Valid: true},
			}); err != nil {
				return created, linked, err
			}
			linked++
		}
	case "novel":
		if f := firstMatch(files, textExts); f != "" {
			if err := w.q.UpsertNovelChapterContent(ctx, sqlcgen.UpsertNovelChapterContentParams{
				ChapterID: ch.ID,
				LocalPath: sql.NullString{String: filepath.Join(chapDir, f), Valid: true},
			}); err != nil {
				return created, linked, err
			}
			linked++
		}
	case "anime":
		if f := firstMatch(files, videoExts); f != "" {
			if err := w.q.UpsertAnimeEpisodeStream(ctx, sqlcgen.UpsertAnimeEpisodeStreamParams{
				ChapterID: ch.ID,
				StreamUrl: sql.NullString{},
				LocalPath: sql.NullString{String: filepath.Join(chapDir, f), Valid: true},
			}); err != nil {
				return created, linked, err
			}
			linked++
		}
	}
	return created, linked, nil
}

func (s *Scanner) upsertMedia(ctx context.Context, externalID, ct, title, cover string) (sqlcgen.Medium, error) {
	var coverArg sql.NullString
	if cover != "" {
		coverArg = sql.NullString{String: cover, Valid: true}
	}
	existing, err := s.q.GetLocalMediaByExternalID(ctx, externalID)
	if err == sql.ErrNoRows {
		created, err := s.q.CreateLocalMedia(ctx, sqlcgen.CreateLocalMediaParams{
			ExternalID:     externalID,
			ContentType:    ct,
			Title:          title,
			CoverLocalPath: coverArg,
		})
		if err != nil {
			return created, err
		}
		if _, err := titles.EnsureLocalSource(ctx, s.q, created); err != nil {
			return created, fmt.Errorf("local source of media %d: %w", created.ID, err)
		}
		if s.enricher != nil {
			s.maybeEnrich(created.ID)
		}
		return created, nil
	}
	if err != nil {
		return sqlcgen.Medium{}, err
	}

	// A rescan runs on every successful connection. Avoid taking SQLite's
	// writer lock for local titles whose effective title and cover are unchanged.
	// A missing cover keeps the existing path, matching UpdateLocalMedia's
	// COALESCE semantics.
	coverUnchanged := !coverArg.Valid ||
		(existing.CoverLocalPath.Valid && existing.CoverLocalPath.String == coverArg.String)
	if existing.Title == title && coverUnchanged {
		return existing, nil
	}

	return s.q.UpdateLocalMedia(ctx, sqlcgen.UpdateLocalMediaParams{
		Title:          title,
		CoverLocalPath: coverArg,
		ID:             existing.ID,
	})
}

func (s *Scanner) maybeEnrich(mediaID int64) {
	anilistrl.Go(15*time.Second, func(ctx context.Context) {
		if err := s.enricher.AutoEnrich(ctx, mediaID); err != nil {
			log.Printf("localsource: metadata auto-enrich for media %d: %v", mediaID, err)
		}
	})
}

type pruner struct {
	root     string
	archives map[string]archiveState
}

type archiveState struct {
	names map[string]bool
	gone  bool // the archive itself is missing
	err   error
}

func newPruner(root string) *pruner {
	return &pruner{root: filepath.Clean(root), archives: map[string]archiveState{}}
}

func (p *pruner) inRoot(path string) bool {
	rel, err := filepath.Rel(p.root, filepath.Clean(path))
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (p *pruner) gone(path string) bool {
	if path == "" {
		return false
	}
	if archivePath, entryName, ok := ParseZipPagePath(path); ok {
		if !p.inRoot(archivePath) {
			return false
		}
		st, cached := p.archives[archivePath]
		if !cached {
			if _, err := os.Stat(archivePath); err != nil {
				st = archiveState{gone: os.IsNotExist(err), err: err}
			} else {
				st.names, st.err = archiveEntryNames(archivePath)
			}
			p.archives[archivePath] = st
		}
		if st.gone {
			return true
		}
		return st.err == nil && !st.names[entryName]
	}
	if docxPath, ok := ParseDocxBookPath(path); ok {
		path = docxPath
	}
	if !p.inRoot(path) {
		return false
	}
	_, err := os.Stat(path)
	return err != nil && os.IsNotExist(err)
}

func (s *Scanner) prune(ctx context.Context, res *Result) (int, error) {
	n := 0
	root := s.LocalDir()
	// A missing root is likely an unmounted drive; don't prune every row.
	rootCheckStarted := time.Now()
	fi, rootErr := os.Stat(root)
	res.PruneFilesystemCheckDuration += time.Since(rootCheckStarted)
	if rootErr != nil || !fi.IsDir() {
		return 0, nil
	}
	p := newPruner(root)

	stampQueryStarted := time.Now()
	stamps, stampErr := s.q.ListLocalTitleStampPaths(ctx)
	res.PruneDatabaseReadDuration += time.Since(stampQueryStarted)
	if stampErr == nil {
		res.PruneStampPathsChecked += len(stamps)
		loopStarted := time.Now()
		var writeDuration time.Duration
		for _, path := range stamps {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				continue
			}
			writeStarted := time.Now()
			if err := s.q.DeleteLocalTitleStamp(ctx, path); err == nil {
				res.PruneStampPathsDeleted++
			}
			writeDuration += time.Since(writeStarted)
		}
		res.PruneDatabaseWriteDuration += writeDuration
		res.PruneFilesystemCheckDuration += time.Since(loopStarted) - writeDuration
	}

	mangaQueryStarted := time.Now()
	pages, err := s.q.ListAllMangaPagePaths(ctx)
	res.PruneDatabaseReadDuration += time.Since(mangaQueryStarted)
	if err != nil {
		return n, err
	}
	res.PruneMangaRowsChecked += len(pages)
	mangaLoopStarted := time.Now()
	var mangaWriteDuration time.Duration
	for _, r := range pages {
		if !p.gone(r.LocalPath.String) {
			continue
		}
		writeStarted := time.Now()
		err := s.q.DeleteMangaPage(ctx, sqlcgen.DeleteMangaPageParams{
			ChapterID: r.ChapterID, PageNumber: r.PageNumber,
		})
		mangaWriteDuration += time.Since(writeStarted)
		if err != nil {
			res.PruneDatabaseWriteDuration += mangaWriteDuration
			res.PruneFilesystemCheckDuration += time.Since(mangaLoopStarted) - mangaWriteDuration
			return n, err
		}
		n++
	}
	res.PruneDatabaseWriteDuration += mangaWriteDuration
	res.PruneFilesystemCheckDuration += time.Since(mangaLoopStarted) - mangaWriteDuration

	novelQueryStarted := time.Now()
	novels, err := s.q.ListAllNovelContentPaths(ctx)
	res.PruneDatabaseReadDuration += time.Since(novelQueryStarted)
	if err != nil {
		return n, err
	}
	res.PruneNovelRowsChecked += len(novels)
	novelLoopStarted := time.Now()
	var novelWriteDuration time.Duration
	for _, r := range novels {
		if !p.gone(r.LocalPath.String) {
			continue
		}
		writeStarted := time.Now()
		err := s.q.DeleteNovelChapterContent(ctx, r.ChapterID)
		novelWriteDuration += time.Since(writeStarted)
		if err != nil {
			res.PruneDatabaseWriteDuration += novelWriteDuration
			res.PruneFilesystemCheckDuration += time.Since(novelLoopStarted) - novelWriteDuration
			return n, err
		}
		n++
	}
	res.PruneDatabaseWriteDuration += novelWriteDuration
	res.PruneFilesystemCheckDuration += time.Since(novelLoopStarted) - novelWriteDuration

	streamQueryStarted := time.Now()
	streams, err := s.q.ListAllEpisodeStreamPaths(ctx)
	res.PruneDatabaseReadDuration += time.Since(streamQueryStarted)
	if err != nil {
		return n, err
	}
	res.PruneEpisodeRowsChecked += len(streams)
	streamLoopStarted := time.Now()
	var streamWriteDuration time.Duration
	for _, r := range streams {
		if !p.gone(r.LocalPath.String) {
			continue
		}
		writeStarted := time.Now()
		err := s.q.DeleteAnimeEpisodeStream(ctx, r.ChapterID)
		streamWriteDuration += time.Since(writeStarted)
		if err != nil {
			res.PruneDatabaseWriteDuration += streamWriteDuration
			res.PruneFilesystemCheckDuration += time.Since(streamLoopStarted) - streamWriteDuration
			return n, err
		}
		n++
	}
	res.PruneDatabaseWriteDuration += streamWriteDuration
	res.PruneFilesystemCheckDuration += time.Since(streamLoopStarted) - streamWriteDuration

	return n, nil
}

var coverFilenames = []string{"cover.jpg", "cover.jpeg", "cover.png", "cover.webp", "cover.avif"}

// findCoverFromEntries preserves findCover's priority and Stat semantics while
// reusing a directory listing already needed to enumerate chapter entries.
func findCoverFromEntries(dir string, entries []os.DirEntry) string {
	available := make(map[string]struct{}, len(coverFilenames))
	for _, entry := range entries {
		for _, candidate := range coverFilenames {
			if entry.Name() == candidate {
				available[candidate] = struct{}{}
				break
			}
		}
	}
	for _, name := range coverFilenames {
		if _, ok := available[name]; !ok {
			continue
		}
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

func findCover(dir string) string {
	for _, name := range coverFilenames {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func isCoverFilename(name string) bool {
	lower := strings.ToLower(name)
	for _, c := range coverFilenames {
		if lower == c {
			return true
		}
	}
	return false
}

func firstMatch(files []string, exts map[string]bool) string {
	for _, f := range files {
		if exts[strings.ToLower(filepath.Ext(f))] {
			return f
		}
	}
	return ""
}

func parseLeadingNumber(s string) float64 {
	start := -1
	for i, r := range s {
		if unicode.IsDigit(r) {
			start = i
			break
		}
	}
	if start < 0 {
		return -1
	}
	end := start
	seenDot := false
	for end < len(s) {
		c := s[end]
		if c >= '0' && c <= '9' {
			end++
			continue
		}
		if c == '.' && !seenDot && end+1 < len(s) && s[end+1] >= '0' && s[end+1] <= '9' {
			seenDot = true
			end++
			continue
		}
		break
	}
	v, err := strconv.ParseFloat(s[start:end], 64)
	if err != nil {
		return -1
	}
	return v
}

type naturalSort []string

func (n naturalSort) Len() int      { return len(n) }
func (n naturalSort) Swap(i, j int) { n[i], n[j] = n[j], n[i] }
func (n naturalSort) Less(i, j int) bool {
	a, b := n[i], n[j]
	for len(a) > 0 && len(b) > 0 {
		ad, bd := a[0] >= '0' && a[0] <= '9', b[0] >= '0' && b[0] <= '9'
		if ad && bd {
			ai, an := leadingDigits(a)
			bi, bn := leadingDigits(b)
			if ai != bi {
				return ai < bi
			}
			a, b = an, bn
			continue
		}
		if a[0] != b[0] {
			return a[0] < b[0]
		}
		a, b = a[1:], b[1:]
	}
	return len(a) < len(b)
}

func leadingDigits(s string) (int64, string) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	v, _ := strconv.ParseInt(s[:i], 10, 64)
	return v, s[i:]
}

// titleStamp sums up a title's chapter files and chapter folders' files by name, size and mtime; "" if one can't be read.
func titleStamp(dir string, names []string) string {
	h := fnv.New64a()
	for _, n := range names {
		path := filepath.Join(dir, n)
		fi, err := os.Stat(path)
		if err != nil {
			return ""
		}
		fmt.Fprintf(h, "%s|%d|%d\n", n, fi.Size(), fi.ModTime().UnixNano())
		if !fi.IsDir() {
			continue
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return ""
		}
		for _, e := range entries {
			info, err := e.Info()
			if err != nil {
				return ""
			}
			fmt.Fprintf(h, " %s|%d|%d\n", e.Name(), info.Size(), info.ModTime().UnixNano())
		}
	}
	return strconv.FormatUint(h.Sum64(), 16)
}
