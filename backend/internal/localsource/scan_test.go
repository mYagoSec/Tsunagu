package localsource_test

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"testing"

	tdb "tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/localsource"
)

func openTestDB(t *testing.T) *sqlcgen.Queries {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	conn, err := tdb.Open(path)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return sqlcgen.New(conn)
}

func writeCBZ(t *testing.T, path string, pageNames ...string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create cbz: %v", err)
	}
	defer f.Close()

	zw := zip.NewWriter(f)
	for _, name := range pageNames {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create entry %q: %v", name, err)
		}
		if _, err := w.Write([]byte("fake-image-bytes-" + name)); err != nil {
			t.Fatalf("write entry %q: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close cbz: %v", err)
	}
}

func TestScanCBZChapter(t *testing.T) {
	q := openTestDB(t)
	mediaDir := t.TempDir()

	titleDir := filepath.Join(mediaDir, "local", "manga", "Solo Leveling")
	if err := os.MkdirAll(titleDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeCBZ(t, filepath.Join(titleDir, "Chapter 1.cbz"), "01.jpg", "02.jpg", "10.jpg")
	writeCBZ(t, filepath.Join(titleDir, "Chapter 2.cbz"), "01.jpg")

	s := localsource.New(q, mediaDir)
	ctx := context.Background()

	res, err := s.Scan(ctx)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if res.MediaTouched != 1 {
		t.Errorf("MediaTouched = %d, want 1", res.MediaTouched)
	}
	if res.ChaptersAdded != 2 {
		t.Errorf("ChaptersAdded = %d, want 2", res.ChaptersAdded)
	}
	if res.FilesLinked != 4 {
		t.Errorf("FilesLinked = %d, want 4", res.FilesLinked)
	}

	media, err := q.GetLocalMediaByExternalID(ctx, "local:manga/Solo Leveling")
	if err != nil {
		t.Fatalf("get media: %v", err)
	}

	chapters, err := q.ListChaptersByMedia(ctx, media.ID)
	if err != nil {
		t.Fatalf("list chapters: %v", err)
	}
	if len(chapters) != 2 {
		t.Fatalf("got %d chapters, want 2", len(chapters))
	}

	var ch1 sqlcgen.Chapter
	for _, c := range chapters {
		if c.Title.String == "Chapter 1" {
			ch1 = c
		}
	}
	if ch1.ID == 0 {
		t.Fatalf("Chapter 1 not found among: %+v", chapters)
	}

	pages, err := q.ListMangaPages(ctx, ch1.ID)
	if err != nil {
		t.Fatalf("list pages: %v", err)
	}
	if len(pages) != 3 {
		t.Fatalf("got %d pages for Chapter 1, want 3", len(pages))
	}
	// Pages should be naturally sorted: 01, 02, 10 (not lexicographic 01, 02, 10 which happens
	// to match here, so also check the page numbering assigns sequential 1..3).
	for i, p := range pages {
		if p.PageNumber != int64(i+1) {
			t.Errorf("page[%d].PageNumber = %d, want %d", i, p.PageNumber, i+1)
		}
		archivePath, entryName, ok := localsource.ParseZipPagePath(p.LocalPath.String)
		if !ok {
			t.Fatalf("page[%d].LocalPath = %q is not a zip page path", i, p.LocalPath.String)
		}
		if archivePath != filepath.Join(titleDir, "Chapter 1.cbz") {
			t.Errorf("page[%d] archivePath = %q", i, archivePath)
		}
		if entryName == "" {
			t.Errorf("page[%d] entryName is empty", i)
		}
	}
}

func TestScanCBZRescanIsIdempotent(t *testing.T) {
	q := openTestDB(t)
	mediaDir := t.TempDir()

	titleDir := filepath.Join(mediaDir, "local", "manga", "Series")
	if err := os.MkdirAll(titleDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeCBZ(t, filepath.Join(titleDir, "Ch 1.cbz"), "01.jpg")

	s := localsource.New(q, mediaDir)
	ctx := context.Background()

	first, err := s.Scan(ctx)
	if err != nil {
		t.Fatalf("first scan: %v", err)
	}
	if first.TitlesChecked != 1 || first.TitlesSkippedUnchanged != 0 || first.ChapterEntriesChecked != 1 {
		t.Fatalf("first scan counters = %+v, want one checked title and one chapter entry without skips", first)
	}
	if first.IngestDuration < first.TitleStampDuration+first.ChapterIngestDuration {
		t.Fatalf("first scan phase totals overlap incorrectly: %+v", first)
	}
	if first.ChapterIngestDuration < first.TransactionBeginDuration+first.TransactionBodyDuration+first.TransactionCommitDuration {
		t.Fatalf("chapter transaction phases exceed chapter ingestion: %+v", first)
	}
	res, err := s.Scan(ctx)
	if err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if res.TitlesChecked != 1 || res.TitlesSkippedUnchanged != 1 || res.ChapterEntriesChecked != 1 {
		t.Fatalf("second scan counters = %+v, want one unchanged title and one chapter entry", res)
	}
	if res.ChapterIngestDuration != 0 || res.TransactionBeginDuration != 0 ||
		res.TransactionBodyDuration != 0 || res.TransactionCommitDuration != 0 {
		t.Fatalf("unchanged scan performed chapter writes: %+v", res)
	}
	if res.ChaptersAdded != 0 {
		t.Errorf("second scan ChaptersAdded = %d, want 0 (already exists)", res.ChaptersAdded)
	}
	if res.FilesLinked != 0 {
		t.Errorf("second scan FilesLinked = %d, want 0 (unchanged title skipped)", res.FilesLinked)
	}
	if pages, _ := q.ListAllMangaPagePaths(ctx); len(pages) != 1 {
		t.Errorf("pages after rescan = %d, want 1", len(pages))
	}

	writeCBZ(t, filepath.Join(titleDir, "Ch 2.cbz"), "01.jpg")
	res, err = s.Scan(ctx)
	if err != nil {
		t.Fatalf("third scan: %v", err)
	}
	if res.TitlesChecked != 1 || res.TitlesSkippedUnchanged != 0 || res.ChapterEntriesChecked != 2 {
		t.Fatalf("third scan counters = %+v, want one changed title and two chapter entries", res)
	}
	if res.ChaptersAdded != 1 {
		t.Errorf("third scan ChaptersAdded = %d, want 1 (new file picked up)", res.ChaptersAdded)
	}
}

func TestScanCBZPruneOnDelete(t *testing.T) {
	q := openTestDB(t)
	mediaDir := t.TempDir()

	titleDir := filepath.Join(mediaDir, "local", "manga", "Series")
	if err := os.MkdirAll(titleDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	cbzPath := filepath.Join(titleDir, "Ch 1.cbz")
	writeCBZ(t, cbzPath, "01.jpg", "02.jpg")

	s := localsource.New(q, mediaDir)
	ctx := context.Background()
	if _, err := s.Scan(ctx); err != nil {
		t.Fatalf("scan: %v", err)
	}

	// Delete the archive outright (without recreating it, so the chapter is
	// no longer picked up by the scan) and confirm the now-orphaned page
	// rows get pruned via gone()'s zip-aware existence check.
	if err := os.Remove(cbzPath); err != nil {
		t.Fatalf("remove: %v", err)
	}

	res, err := s.Scan(ctx)
	if err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if res.RowsPruned < 1 {
		t.Errorf("RowsPruned = %d, want >= 1", res.RowsPruned)
	}
}

func TestScanSkipsCorruptArchive(t *testing.T) {
	q := openTestDB(t)
	mediaDir := t.TempDir()

	broken := filepath.Join(mediaDir, "local", "manga", "A Broken")
	fine := filepath.Join(mediaDir, "local", "manga", "B Fine")
	for _, d := range []string{broken, fine} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(broken, "Chapter 1.cbz"), []byte("not a zip"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	writeCBZ(t, filepath.Join(broken, "Chapter 2.cbz"), "01.jpg")
	writeCBZ(t, filepath.Join(fine, "Chapter 1.cbz"), "01.jpg", "02.jpg")

	res, err := localsource.New(q, mediaDir).Scan(context.Background())
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if res.MediaTouched != 2 || res.ChaptersAdded != 2 || res.FilesLinked != 3 {
		t.Errorf("got %+v, want 2 media, 2 chapters, 3 files", res)
	}
}

func TestScanSkipsUnchangedMediaWritesAndPersistsCoverChanges(t *testing.T) {
	conn, err := tdb.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer conn.Close()

	mediaDir := t.TempDir()
	titleDir := filepath.Join(mediaDir, "local", "manga", "Series")
	if err := os.MkdirAll(titleDir, 0o755); err != nil {
		t.Fatalf("mkdir title: %v", err)
	}
	writeCBZ(t, filepath.Join(titleDir, "Chapter 1.cbz"), "01.jpg")
	coverJPG := filepath.Join(titleDir, "cover.jpg")
	if err := os.WriteFile(coverJPG, []byte("cover-jpg"), 0o644); err != nil {
		t.Fatalf("write initial cover: %v", err)
	}
	coverPNG := filepath.Join(titleDir, "cover.png")
	if err := os.WriteFile(coverPNG, []byte("cover-png"), 0o644); err != nil {
		t.Fatalf("write alternate cover: %v", err)
	}

	ctx := context.Background()
	q := sqlcgen.New(conn)
	scanner := localsource.New(q, mediaDir)
	if _, err := scanner.Scan(ctx); err != nil {
		t.Fatalf("initial scan: %v", err)
	}
	media, err := q.GetLocalMediaByExternalID(ctx, "local:manga/Series")
	if err != nil {
		t.Fatalf("get initial media: %v", err)
	}
	if !media.CoverLocalPath.Valid || media.CoverLocalPath.String != coverJPG {
		t.Fatalf("initial cover = %+v, want priority cover %q", media.CoverLocalPath, coverJPG)
	}

	// This temporary audit trigger proves whether the next scan issues an
	// UPDATE at all, rather than only checking that the final values match.
	if _, err := conn.Exec(`
		CREATE TABLE local_media_update_audit (media_id INTEGER NOT NULL);
		CREATE TRIGGER audit_local_media_updates
		AFTER UPDATE OF title, cover_local_path ON media
		BEGIN
			INSERT INTO local_media_update_audit (media_id) VALUES (NEW.id);
		END;
	`); err != nil {
		t.Fatalf("create update audit: %v", err)
	}

	unchanged, err := scanner.Scan(ctx)
	if err != nil {
		t.Fatalf("unchanged scan: %v", err)
	}
	if unchanged.TitlesSkippedUnchanged != 1 {
		t.Fatalf("unchanged scan counters = %+v, want one unchanged title", unchanged)
	}
	var updates int
	if err := conn.QueryRow("SELECT COUNT(*) FROM local_media_update_audit").Scan(&updates); err != nil {
		t.Fatalf("count unchanged updates: %v", err)
	}
	if updates != 0 {
		t.Fatalf("unchanged scan issued %d media UPDATEs, want 0", updates)
	}

	// Cover filenames are deliberately excluded from the chapter stamp. A
	// changed cover must still be persisted even while chapters remain unchanged.
	if err := os.Remove(coverJPG); err != nil {
		t.Fatalf("remove old cover: %v", err)
	}
	changed, err := scanner.Scan(ctx)
	if err != nil {
		t.Fatalf("cover-change scan: %v", err)
	}
	if changed.TitlesSkippedUnchanged != 1 {
		t.Fatalf("cover-change scan counters = %+v, want chapter stamp unchanged", changed)
	}
	if err := conn.QueryRow("SELECT COUNT(*) FROM local_media_update_audit").Scan(&updates); err != nil {
		t.Fatalf("count cover updates: %v", err)
	}
	if updates != 1 {
		t.Fatalf("cover-change scan issued %d media UPDATEs, want exactly 1", updates)
	}
	media, err := q.GetLocalMediaByExternalID(ctx, "local:manga/Series")
	if err != nil {
		t.Fatalf("get scanned media: %v", err)
	}
	if !media.CoverLocalPath.Valid || media.CoverLocalPath.String != coverPNG {
		t.Fatalf("cover path = %+v, want %q", media.CoverLocalPath, coverPNG)
	}
}
