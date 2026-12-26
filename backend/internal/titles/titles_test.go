package titles_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strconv"
	"testing"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/titles"
)

type fixture struct {
	t     *testing.T
	ctx   context.Context
	db    *sql.DB
	q     *sqlcgen.Queries
	store *titles.Store
	exts  map[string]sqlcgen.Extension
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	conn, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	f := &fixture{t: t, ctx: context.Background(), db: conn, q: sqlcgen.New(conn), store: titles.New(conn), exts: map[string]sqlcgen.Extension{}}
	f.exec(`INSERT INTO repositories (id, index_url) VALUES (1, 'https://r/index.min.json')`)
	for i, pkg := range []string{"src.a", "src.b", "src.c"} {
		f.exec(`INSERT INTO extensions (id, repository_id, package_name, name, version, content_type, lang, apk_url, installed)
			VALUES (?, 1, ?, ?, '1', 'manga', 'en', 'x.apk', 1)`, i+1, pkg, "Source "+pkg[4:])
		ext, err := f.q.GetExtensionByPackageName(f.ctx, pkg)
		if err != nil {
			t.Fatal(err)
		}
		f.exts[pkg] = ext
	}
	return f
}

func (f *fixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.ctx, q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

func (f *fixture) int(q string, args ...any) int64 {
	f.t.Helper()
	var v int64
	if err := f.db.QueryRowContext(f.ctx, q, args...).Scan(&v); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
	return v
}

func (f *fixture) listing(pkg, id, title string) titles.Listing {
	return titles.Listing{Extension: f.exts[pkg], ExternalID: id, Title: title, Description: title + " description", WithDetails: true}
}

// title creates a title from a source and gives that source chapters numbered nums.
func (f *fixture) title(pkg, id, name string, nums ...float64) (sqlcgen.Medium, sqlcgen.MediaSource) {
	f.t.Helper()
	m, src, err := f.store.ForSource(f.ctx, f.listing(pkg, id, name))
	if err != nil {
		f.t.Fatal(err)
	}
	f.chapters(src, nums...)
	return m, src
}

func (f *fixture) chapters(src sqlcgen.MediaSource, nums ...float64) {
	f.t.Helper()
	for i, n := range nums {
		if _, err := f.q.CreateChapter(f.ctx, sqlcgen.CreateChapterParams{
			MediaID: src.MediaID, SourceID: src.ID, ExternalID: src.PackageName + "/" + src.ExternalID + "/" + fmtNum(n),
			Number: sql.NullFloat64{Float64: n, Valid: true}, SourceOrder: sql.NullInt64{Int64: int64(i), Valid: true},
		}); err != nil {
			f.t.Fatal(err)
		}
	}
}

func fmtNum(n float64) string { return strconv.FormatFloat(n, 'f', -1, 64) }

// visible maps each chapter number of the title's chapter list to the package serving it.
func (f *fixture) visible(mediaID int64) map[float64]string {
	f.t.Helper()
	rows, err := f.db.QueryContext(f.ctx, `SELECT c.number, s.package_name FROM chapters c JOIN media_sources s ON s.id = c.source_id
		WHERE c.media_id = ? AND c.source_id IN (SELECT source_id FROM active_sources)`, mediaID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	out := map[float64]string{}
	for rows.Next() {
		var n float64
		var pkg string
		if err := rows.Scan(&n, &pkg); err != nil {
			f.t.Fatal(err)
		}
		if prev, dup := out[n]; dup {
			f.t.Fatalf("chapter %v listed twice (%s and %s)", n, prev, pkg)
		}
		out[n] = pkg
	}
	return out
}

func (f *fixture) chapterID(pkg, entry string, n float64) int64 {
	return f.int(`SELECT c.id FROM chapters c JOIN media_sources s ON s.id = c.source_id
		WHERE s.package_name = ? AND s.external_id = ? AND c.number = ?`, pkg, entry, n)
}

// A Mihon extension package can register several language-specific sources.
// The same source entry URL must remain associated with the exact Source ID
// so reader page requests never cross from one language variant to another.
func TestLanguageVariantsOfOnePackageKeepDistinctChapterRoutes(t *testing.T) {
	f := newFixture(t)

	english := f.exts["src.a"]
	english.SourceID = 11001
	portuguese := english
	portuguese.SourceID = 22002

	mEnglish, srcEnglish, err := f.store.ForSource(f.ctx, titles.Listing{
		Extension: english, ExternalID: "/same-work", Title: "Same Work", WithDetails: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.chapters(srcEnglish, 1, 2)

	mPortuguese, srcPortuguese, err := f.store.ForSource(f.ctx, titles.Listing{
		Extension: portuguese, ExternalID: "/same-work", Title: "Same Work", WithDetails: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if mEnglish.ID != mPortuguese.ID {
		t.Fatalf("language variants of the same package entry created separate titles: English=%d Portuguese=%d", mEnglish.ID, mPortuguese.ID)
	}
	if srcEnglish.ID == srcPortuguese.ID {
		t.Fatal("two language variants with distinct source IDs were collapsed into one source row")
	}
	if srcPortuguese.Priority <= srcEnglish.Priority {
		t.Fatalf("second language source priority = %d, want after active source priority %d", srcPortuguese.Priority, srcEnglish.Priority)
	}
	f.chapters(srcPortuguese, 1, 2)

	for _, tc := range []struct {
		name     string
		media    sqlcgen.Medium
		source   sqlcgen.MediaSource
		wantRoute string
	}{
		{name: "English", media: mEnglish, source: srcEnglish, wantRoute: "ext-1@11001"},
		{name: "Portuguese", media: mPortuguese, source: srcPortuguese, wantRoute: "ext-1@22002"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, chapterNumber := range []float64{1, 2} {
				var chapterID, chapterSourceID int64
				if err := f.db.QueryRowContext(f.ctx, `SELECT id, source_id FROM chapters WHERE source_id = ? AND number = ?`, tc.source.ID, chapterNumber).Scan(&chapterID, &chapterSourceID); err != nil {
					t.Fatal(err)
				}
				if chapterSourceID != tc.source.ID {
					t.Fatalf("chapter %v belongs to source %d, want %d", chapterNumber, chapterSourceID, tc.source.ID)
				}
				ctx, err := f.q.GetChapterDownloadContext(f.ctx, chapterID)
				if err != nil {
					t.Fatal(err)
				}
				if ctx.ExtensionPackageName != tc.wantRoute {
					t.Fatalf("chapter %v routes to %q, want %q", chapterNumber, ctx.ExtensionPackageName, tc.wantRoute)
				}
			}

			found, err := f.q.GetMediaSourceByIdentity(f.ctx, sqlcgen.GetMediaSourceByIdentityParams{
				PackageName: english.PackageName, ExternalID: "/same-work", LegacySourceID: tc.source.LegacySourceID.Int64,
			})
			if err != nil {
				t.Fatal(err)
			}
			if found.ID != tc.source.ID || found.MediaID != tc.media.ID {
				t.Fatalf("source identity resolved to source %d/media %d, want source %d/media %d", found.ID, found.MediaID, tc.source.ID, tc.media.ID)
			}
		})
	}
}


func TestAttachPersistsExplicitLanguageVariantOnLegacySourceRows(t *testing.T) {
	for _, crossTitle := range []bool{false, true} {
		name := "same title"
		if crossTitle {
			name = "source from another title"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			base := f.exts["src.a"] // legacy row with no variant ID
			original, originalSource, err := f.store.ForSource(f.ctx, titles.Listing{
				Extension: base, ExternalID: "/language-work", Title: "Language Work",
			})
			if err != nil {
				t.Fatal(err)
			}
			f.chapters(originalSource, 1, 2)

			target := original
			if crossTitle {
				target, _ = f.title("src.b", "/other-work", "Other Work", 7)
			}
			portuguese := base
			portuguese.SourceID = 22002
			attached, err := f.store.Attach(f.ctx, target.ID, titles.Listing{
				Extension: portuguese, ExternalID: "/language-work", Title: "Language Work",
			}, false)
			if err != nil {
				t.Fatal(err)
			}
			if attached.MediaID != target.ID {
				t.Fatalf("attached source media ID = %d, want target %d", attached.MediaID, target.ID)
			}
			if attached.ID != originalSource.ID {
				t.Fatalf("attached source ID = %d, want existing legacy source %d", attached.ID, originalSource.ID)
			}
			if !attached.LegacySourceID.Valid || attached.LegacySourceID.Int64 != portuguese.SourceID {
				t.Fatalf("legacy source ID = %+v, want selected PT-BR variant %d", attached.LegacySourceID, portuguese.SourceID)
			}

			resolved, err := f.q.GetMediaSourceByExtensionID(f.ctx, sqlcgen.GetMediaSourceByExtensionIDParams{
				ExtensionID: portuguese.ID,
				ExternalID: "/language-work",
				LegacySourceID: portuguese.SourceID,
			})
			if err != nil {
				t.Fatalf("resolve attached language variant: %v", err)
			}
			if resolved.ID != originalSource.ID || !resolved.LegacySourceID.Valid || resolved.LegacySourceID.Int64 != portuguese.SourceID {
				t.Fatalf("resolved source = %+v; want exact PT-BR source row %d", resolved, originalSource.ID)
			}
		})
	}
}

func TestMissingLanguageVariantKeepsItsSourceMetadata(t *testing.T) {
	f := newFixture(t)
	ext := f.exts["src.a"]
	ext.SourceID = 31001
	m, src, err := f.store.ForSource(f.ctx, titles.Listing{
		Extension: ext, ExternalID: "/pt-work", Title: "Portuguese Work", WithDetails: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.chapters(src, 1)

	variant := sqlcgen.ExtensionSourceVariant{
		PackageName: ext.PackageName,
		SourceID: ext.SourceID,
		ExtensionID: sql.NullInt64{Int64: ext.ID, Valid: true},
		Name: "Example Portuguese",
		Lang: "pt-BR",
		IconUrl: sql.NullString{String: "https://example.test/icon.png", Valid: true},
		ContentType: "manga",
		SupportsLatest: true,
		IsPreferred: false,
	}
	if err := f.q.UpsertExtensionSourceVariant(f.ctx, variant); err != nil {
		t.Fatal(err)
	}

	rows, err := f.q.ListSourcesOfTitles(f.ctx, []int64{m.ID})
	if err != nil || len(rows) != 1 {
		t.Fatalf("list source metadata: %d rows, %v", len(rows), err)
	}
	assertVariantMetadata := func(row sqlcgen.ListSourcesOfTitlesRow, available bool) {
		t.Helper()
		if row.Available != available {
			t.Errorf("source available = %v, want %v", row.Available, available)
		}
		if row.MediaSource.ExtensionName != "Example Portuguese" ||
			!row.ExtensionLang.Valid || row.ExtensionLang.String != "pt-BR" ||
			!row.ExtensionIconURL.Valid || row.ExtensionIconURL.String != "https://example.test/icon.png" {
			t.Errorf("variant metadata was lost: name=%q lang=%+v icon=%+v",
				row.MediaSource.ExtensionName, row.ExtensionLang, row.ExtensionIconURL)
		}
	}

	assertVariantMetadata(rows[0], true)
	if err := f.q.MarkExtensionSourceVariantsUnavailableByExtensionID(f.ctx, ext.ID); err != nil {
		t.Fatal(err)
	}
	rows, err = f.q.ListSourcesOfTitles(f.ctx, []int64{m.ID})
	if err != nil || len(rows) != 1 {
		t.Fatalf("list missing source metadata: %d rows, %v", len(rows), err)
	}
	assertVariantMetadata(rows[0], false)

	// When a later extension build registers this language again, the same catalog
	// record becomes available without losing the title's original source identity.
	// Simulate removing the repository entry after the extension itself was deleted.
	// Reinstalling it should relink the source row when the retained catalog variant is upserted.
	f.exec(`UPDATE media_sources SET extension_id = NULL, extension_removed_at = CURRENT_TIMESTAMP WHERE id = ?`, src.ID)
	if err := f.q.UpsertExtensionSourceVariant(f.ctx, variant); err != nil {
		t.Fatal(err)
	}
	rows, err = f.q.ListSourcesOfTitles(f.ctx, []int64{m.ID})
	if err != nil || len(rows) != 1 {
		t.Fatalf("list restored source metadata: %d rows, %v", len(rows), err)
	}
	assertVariantMetadata(rows[0], true)
	if !rows[0].MediaSource.ExtensionID.Valid || rows[0].MediaSource.ExtensionID.Int64 != ext.ID ||
		rows[0].MediaSource.ExtensionRemovedAt.Valid {
		t.Fatalf("reinstalled extension did not relink its source: %+v", rows[0].MediaSource)
	}
}

func TestForSourceFindsTheTitleThroughAnyOfItsSources(t *testing.T) {
	f := newFixture(t)
	m, _ := f.title("src.a", "/a", "Title A")
	if m.SyncKey.String != titles.Key("src.a", "/a") {
		t.Fatalf("sync key %q", m.SyncKey.String)
	}
	if _, err := f.store.Attach(f.ctx, m.ID, f.listing("src.b", "/b", "Title on B"), false); err != nil {
		t.Fatal(err)
	}
	l := f.listing("src.b", "/b", "Renamed on B")
	l.CoverURL = "https://b.example/cover.jpg"
	got, src, err := f.store.ForSource(f.ctx, l)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != m.ID {
		t.Fatalf("the other source's entry opened title %d, want %d", got.ID, m.ID)
	}
	if got.Title != "Title A" {
		t.Fatalf("a non-active source's listing renamed the title to %q", got.Title)
	}
	// Each source keeps what it says about the entry, for comparing a title's sources.
	if src.Title != "Renamed on B" || src.CoverUrl.String != "https://b.example/cover.jpg" || src.Description.String != "Renamed on B description" {
		t.Fatalf("source listing %+v", src)
	}
	if n := f.int(`SELECT COUNT(*) FROM media`); n != 1 {
		t.Fatalf("%d titles, want 1", n)
	}
}

func TestTheChapterListIsTheActiveSources(t *testing.T) {
	f := newFixture(t)
	m, _ := f.title("src.a", "/a", "T", 1, 2, 3)
	b, err := f.store.Attach(f.ctx, m.ID, f.listing("src.b", "/b", "T"), false)
	if err != nil {
		t.Fatal(err)
	}
	f.chapters(b, 2, 3, 4)
	// Sources number chapters their own way, so nothing is filled in from another source.
	want := map[float64]string{1: "src.a", 2: "src.a", 3: "src.a"}
	if got := f.visible(m.ID); !equal(got, want) {
		t.Fatalf("chapter list %v, want %v", got, want)
	}
	// Not even a downloaded copy on another source.
	f.exec(`INSERT INTO downloads (chapter_id, status) VALUES (?, 'done')`, f.chapterID("src.b", "/b", 4))
	if got := f.visible(m.ID); !equal(got, want) {
		t.Fatalf("chapter list after a download on the other source %v", got)
	}
}

func TestSwitchingSourcesKeepsTheTitle(t *testing.T) {
	f := newFixture(t)
	m, _ := f.title("src.a", "/a", "T", 1, 2)
	b, err := f.store.Attach(f.ctx, m.ID, f.listing("src.b", "/b", "T"), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SetActive(f.ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	f.chapters(b, 1, 2, 3)
	got, err := f.q.GetMedia(f.ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ExternalID != "/b" || got.ExtensionID.Int64 != f.exts["src.b"].ID {
		t.Fatalf("title's active source is %d %s, want src.b /b", got.ExtensionID.Int64, got.ExternalID)
	}
	if v := f.visible(m.ID); !equal(v, map[float64]string{1: "src.b", 2: "src.b", 3: "src.b"}) {
		t.Fatalf("after switching, chapters come from %v", v)
	}
	if got.SyncKey.String != titles.Key("src.a", "/a") {
		t.Fatalf("switching changed the sync key to %q", got.SyncKey.String)
	}
	// And back.
	a, err := f.q.GetMediaSourceByIdentity(f.ctx, sqlcgen.GetMediaSourceByIdentityParams{PackageName: "src.a", ExternalID: "/a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SetActive(f.ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if v := f.visible(m.ID); !equal(v, map[float64]string{1: "src.a", 2: "src.a"}) {
		t.Fatalf("after switching back, chapters come from %v", v)
	}
	if err := f.store.Reorder(f.ctx, m.ID, []int64{a.ID}); !errors.Is(err, titles.ErrWrongSources) {
		t.Fatalf("reorder missing a source: %v", err)
	}
}

func TestMergingTitlesCombinesThem(t *testing.T) {
	f := newFixture(t)
	into, _ := f.title("src.a", "/a", "Kept", 1, 2, 3)
	from, _ := f.title("src.b", "/b", "Merged", 2, 3, 4)
	f.exec(`UPDATE media SET added_at = '2026-01-01 00:00:00' WHERE id = ?`, from.ID)
	merged3 := f.chapterID("src.b", "/b", 3)
	f.exec(`INSERT INTO reading_progress (media_id, chapter_id, progress, completed) VALUES (?, ?, 1, 1)`, from.ID, merged3)
	f.exec(`INSERT INTO folders (id, name, kind) VALUES (50, 'Reading', 'custom')`)
	f.exec(`INSERT INTO media_folders (media_id, folder_id) VALUES (?, 50)`, from.ID)
	f.exec(`DELETE FROM sync_dirty`)

	if err := f.store.Merge(f.ctx, into.ID, from.ID, false); err != nil {
		t.Fatal(err)
	}
	if n := f.int(`SELECT COUNT(*) FROM media WHERE id = ?`, from.ID); n != 0 {
		t.Fatal("merged title still there")
	}
	if n := f.int(`SELECT COUNT(*) FROM media_sources WHERE media_id = ?`, into.ID); n != 2 {
		t.Fatalf("%d sources after merging, want 2", n)
	}
	if got := f.visible(into.ID); !equal(got, map[float64]string{1: "src.a", 2: "src.a", 3: "src.a"}) {
		t.Fatalf("merged chapter list %v, want the kept title's own", got)
	}
	// The merged title's reading state stays on its own chapters, now part of the kept title; nothing
	// is matched across sources by number.
	if n := f.int(`SELECT COUNT(*) FROM reading_progress WHERE chapter_id = ? AND media_id = ?`, merged3, into.ID); n != 1 {
		t.Fatal("the merged title's progress didn't move with its chapter")
	}
	if n := f.int(`SELECT COUNT(*) FROM reading_progress WHERE chapter_id = ?`, f.chapterID("src.a", "/a", 3)); n != 0 {
		t.Fatal("merging copied reading state onto another source's chapter")
	}
	if n := f.int(`SELECT COUNT(*) FROM media_folders WHERE media_id = ? AND folder_id = 50`, into.ID); n != 1 {
		t.Fatal("folder didn't carry over")
	}
	if a := f.int(`SELECT COUNT(*) FROM media WHERE id = ? AND added_at = '2026-01-01 00:00:00'`, into.ID); a != 1 {
		t.Fatal("library date isn't the earlier of the two")
	}
	if id := f.int(`SELECT media_id FROM media_sync_aliases WHERE key = ?`, titles.Key("src.b", "/b")); id != into.ID {
		t.Fatalf("merged title's key leads to %d", id)
	}
	if n := f.int(`SELECT COUNT(*) FROM sync_dirty WHERE kind = 'library' AND op = 'remove'`); n != 0 {
		t.Fatal("merging told other devices the title was removed")
	}
	if n := f.int(`SELECT COUNT(*) FROM sync_dirty WHERE kind = 'title_source' AND field = ?`, titles.Key("src.b", "/b")); n != 1 {
		t.Fatal("merging didn't share the moved source")
	}
}

func TestAttachingAnotherTitlesSourceMergesIt(t *testing.T) {
	f := newFixture(t)
	into, _ := f.title("src.a", "/a", "A", 1)
	other, _ := f.title("src.b", "/b", "B", 1, 2)
	if _, err := f.store.Attach(f.ctx, into.ID, f.listing("src.b", "/b", "B"), false); err != nil {
		t.Fatal(err)
	}
	if n := f.int(`SELECT COUNT(*) FROM media WHERE id = ?`, other.ID); n != 0 {
		t.Fatal("the entry's own title wasn't merged in")
	}
	if n := f.int(`SELECT COUNT(*) FROM chapters WHERE media_id = ?`, into.ID); n != 3 {
		t.Fatalf("%d chapters on the title, want both sources' 3", n)
	}
}

func TestRemovingASourceTakesItsChapters(t *testing.T) {
	f := newFixture(t)
	m, _ := f.title("src.a", "/a", "T", 1, 2)
	b, err := f.store.Attach(f.ctx, m.ID, f.listing("src.b", "/b", "T"), false)
	if err != nil {
		t.Fatal(err)
	}
	f.chapters(b, 1, 2, 3)
	f.exec(`INSERT INTO reading_progress (media_id, chapter_id, progress, completed) VALUES (?, ?, 1, 1)`, m.ID, f.chapterID("src.a", "/a", 2))
	f.exec(`INSERT INTO reading_progress (media_id, chapter_id, progress, completed) VALUES (?, ?, 1, 1)`, m.ID, f.chapterID("src.b", "/b", 2))
	f.exec(`INSERT INTO downloads (chapter_id, status) VALUES (?, 'done')`, f.chapterID("src.b", "/b", 3))
	var deleted []int64
	if _, err := f.store.Remove(f.ctx, b.ID, func(_ context.Context, ids []int64) error {
		deleted = ids
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 1 {
		t.Fatalf("downloads handed over: %v", deleted)
	}
	if n := f.int(`SELECT COUNT(*) FROM chapters WHERE source_id = ?`, b.ID); n != 0 {
		t.Fatal("the removed source's chapters are still there")
	}
	if n := f.int(`SELECT COUNT(*) FROM reading_progress WHERE chapter_id = ? AND completed`, f.chapterID("src.a", "/a", 2)); n != 1 {
		t.Fatal("removing a source touched progress on the source that stays")
	}
	a, _ := f.q.GetMediaSourceByIdentity(f.ctx, sqlcgen.GetMediaSourceByIdentityParams{PackageName: "src.a", ExternalID: "/a"})
	if _, err := f.store.Remove(f.ctx, a.ID, nil); !errors.Is(err, titles.ErrLastSource) {
		t.Fatalf("removing the last source: %v", err)
	}
}

func TestSplittingASourceMakesItsOwnTitle(t *testing.T) {
	f := newFixture(t)
	m, _ := f.title("src.a", "/a", "T", 1)
	b, err := f.store.Attach(f.ctx, m.ID, f.listing("src.b", "/b", "Other work"), false)
	if err != nil {
		t.Fatal(err)
	}
	f.chapters(b, 1, 2)
	f.exec(`UPDATE media SET added_at = CURRENT_TIMESTAMP WHERE id = ?`, m.ID)
	split, err := f.store.Split(f.ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if split.Title != "Other work" || !split.AddedAt.Valid {
		t.Fatalf("split title %+v", split)
	}
	if got := f.visible(split.ID); !equal(got, map[float64]string{1: "src.b", 2: "src.b"}) {
		t.Fatalf("split title's chapters %v", got)
	}
	if got := f.visible(m.ID); !equal(got, map[float64]string{1: "src.a"}) {
		t.Fatalf("original's chapters %v", got)
	}
	if split.SyncKey.String != titles.Key("src.b", "/b") {
		t.Fatalf("split title's key %q", split.SyncKey.String)
	}
}

func TestReadingFallsBackToAnotherSource(t *testing.T) {
	f := newFixture(t)
	m, _ := f.title("src.a", "/a", "T", 1)
	b, err := f.store.Attach(f.ctx, m.ID, f.listing("src.b", "/b", "T"), false)
	if err != nil {
		t.Fatal(err)
	}
	f.chapters(b, 1)
	own := f.chapterID("src.a", "/a", 1)
	sv := titles.NewServing(f.q)
	tried := []string{}
	pages, used, err := titles.Try(f.ctx, sv, own, func(x titles.Fetch) (int, error) {
		tried = append(tried, x.ExtensionPackageName)
		if x.ExtensionPackageName == "ext-1" {
			return 0, errors.New("source down")
		}
		return 12, nil
	})
	if err != nil || pages != 12 {
		t.Fatalf("fallback: %d pages, %v", pages, err)
	}
	if used.ChapterID != own || used.ExtensionPackageName != "ext-2" || used.SourceEntryID != "/b" {
		t.Fatalf("served as %+v", used)
	}
	if len(tried) != 2 || tried[0] != "ext-1" {
		t.Fatalf("tried %v", tried)
	}
	// The next fetch of the chapter goes straight to the source that worked.
	c, err := sv.Candidates(f.ctx, own)
	if err != nil || c[0].ExtensionPackageName != "ext-2" {
		t.Fatalf("candidates after fallback: %+v %v", c, err)
	}
}

func equal(a, b map[float64]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestATitleHasOneActiveSource(t *testing.T) {
	f := newFixture(t)
	m, _ := f.title("src.a", "/a", "T")
	if _, err := f.db.ExecContext(f.ctx, `INSERT INTO media_sources (media_id, package_name, external_id, priority) VALUES (?, 'src.b', '/b', 0)`, m.ID); err == nil {
		t.Fatal("a second source at priority 0 was accepted")
	}
}

func TestForSourcesRecordsAPageInOneGo(t *testing.T) {
	f := newFixture(t)
	existing, _ := f.title("src.a", "/1", "One")
	found, err := f.store.ForSources(f.ctx, []titles.Listing{
		f.listing("src.a", "/1", "One"), f.listing("src.a", "/2", "Two"), f.listing("src.a", "/3", "Three"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 3 || found[0].Title.ID != existing.ID || found[1].Title.Title != "Two" || found[2].Source.ExternalID != "/3" {
		t.Fatalf("found %+v", found)
	}
	if n := f.int(`SELECT COUNT(*) FROM media`); n != 3 {
		t.Fatalf("%d titles, want 3", n)
	}
}

// The page server reads into the next chapter by number, on the same source.
func TestNextChapterIsTheNextNumberOnTheSameSource(t *testing.T) {
	f := newFixture(t)
	_, a := f.title("src.a", "/a", "T", 1, 2, 2.5, 3)
	m := a.MediaID
	b, err := f.store.Attach(f.ctx, m, f.listing("src.b", "/b", "T"), false)
	if err != nil {
		t.Fatal(err)
	}
	f.chapters(b, 2.1)
	next := func(n float64) (float64, error) {
		id, err := f.q.GetNextChapterID(f.ctx, f.chapterID("src.a", "/a", n))
		if err != nil {
			return 0, err
		}
		c, err := f.q.GetChapter(f.ctx, id)
		return c.Number.Float64, err
	}
	if n, err := next(2); err != nil || n != 2.5 {
		t.Errorf("after 2: %v %v, want 2.5 (not the other source's 2.1)", n, err)
	}
	if _, err := next(3); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("after the last chapter: %v", err)
	}
}

// A merged title's key stays an alias of the title it merged into; once its source leaves (split off or
// removed) the alias goes, so the key is free for a title of its own and that title syncs.
func TestASourceLeavingATitleFreesItsKey(t *testing.T) {
	f := newFixture(t)
	into, _ := f.title("src.a", "/a", "A", 1)
	from, _ := f.title("src.b", "/b", "B", 1)
	f.exec(`UPDATE media SET added_at = CURRENT_TIMESTAMP WHERE id IN (?, ?)`, into.ID, from.ID)
	if err := f.store.Merge(f.ctx, into.ID, from.ID, false); err != nil {
		t.Fatal(err)
	}
	b, _ := f.q.GetMediaSourceByIdentity(f.ctx, sqlcgen.GetMediaSourceByIdentityParams{PackageName: "src.b", ExternalID: "/b"})
	f.exec(`DELETE FROM sync_dirty`)
	split, err := f.store.Split(f.ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if split.SyncKey.String != titles.Key("src.b", "/b") {
		t.Fatalf("split title's key %q, want the source's own key", split.SyncKey.String)
	}
	if n := f.int(`SELECT COUNT(*) FROM media_sync_aliases WHERE key = ?`, titles.Key("src.b", "/b")); n != 0 {
		t.Fatal("the merged title's alias outlived the split")
	}
	// Other devices learn the source left the original title and arrived at the split one.
	if n := f.int(`SELECT COUNT(*) FROM sync_dirty WHERE kind = 'title_source' AND key = ? AND field = ? AND op = 'remove'`,
		titles.Key("src.a", "/a"), titles.Key("src.b", "/b")); n != 1 {
		t.Fatalf("%d removals recorded for the original title, want 1", n)
	}
	if n := f.int(`SELECT COUNT(*) FROM sync_dirty WHERE kind = 'title_source' AND key = ? AND op = 'add'`, split.SyncKey.String); n != 1 {
		t.Fatalf("%d arrivals recorded for the split title, want 1", n)
	}

	// Removing a merged source frees its key the same way.
	c, _ := f.title("src.c", "/c", "C", 1)
	if err := f.store.Merge(f.ctx, into.ID, c.ID, false); err != nil {
		t.Fatal(err)
	}
	cs, _ := f.q.GetMediaSourceByIdentity(f.ctx, sqlcgen.GetMediaSourceByIdentityParams{PackageName: "src.c", ExternalID: "/c"})
	if _, err := f.store.Remove(f.ctx, cs.ID, nil); err != nil {
		t.Fatal(err)
	}
	again, _, err := f.store.ForSource(f.ctx, f.listing("src.c", "/c", "C"))
	if err != nil || again.SyncKey.String != titles.Key("src.c", "/c") {
		t.Fatalf("re-added entry's key %q (%v), want its own", again.SyncKey.String, err)
	}
}

// Splitting off the source a title was first added from: that key stays with the original, and the split
// title takes it marked as split, the same key every device derives.
func TestSplittingTheFirstSourceUsesTheSplitKey(t *testing.T) {
	f := newFixture(t)
	m, a := f.title("src.a", "/a", "A", 1)
	if _, err := f.store.Attach(f.ctx, m.ID, f.listing("src.b", "/b", "B"), false); err != nil {
		t.Fatal(err)
	}
	split, err := f.store.Split(f.ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := titles.Key("src.a", "/a") + titles.SplitSuffix; split.SyncKey.String != want {
		t.Fatalf("split title's key %q, want %q", split.SyncKey.String, want)
	}
	if orig, _ := f.q.GetMedia(f.ctx, m.ID); orig.SyncKey.String != titles.Key("src.a", "/a") {
		t.Fatalf("original title's key changed to %q", orig.SyncKey.String)
	}
}

func TestForSourceRelinksImportedUnavailableVariantAfterExtensionInstall(t *testing.T) {
	f := newFixture(t)
	ext := f.exts["src.a"]
	ext.SourceID = 42002

	// This is the row created by an import after the extension became unavailable.
	// The package name and source ID survived, so the original source is identifiable.
	f.exec(`INSERT INTO media (id, extension_name, external_id, content_type, title, added_at)
		VALUES (9000, 'Unavailable Source #42002', '/same-work', 'manga', 'Saved Work', CURRENT_TIMESTAMP)`)
	f.exec(`INSERT INTO media_sources
		(id, media_id, kind, extension_id, extension_name, package_name, external_id, title,
		 priority, extension_removed_at, legacy_source_id)
		VALUES (9001, 9000, 'extension', NULL, 'Unavailable Source #42002', 'src.a', '/same-work',
		        'Saved Work', 0, CURRENT_TIMESTAMP, 42002)`)

	m, src, err := f.store.ForSource(f.ctx, titles.Listing{
		Extension: ext, ExternalID: "/same-work", Title: "Saved Work", WithDetails: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != 9000 {
		t.Fatalf("reinstalled source created a duplicate media row %d; want the imported row 9000", m.ID)
	}
	if src.ID != 9001 {
		t.Fatalf("reinstalled source created source row %d; want the imported row 9001", src.ID)
	}
	if !src.ExtensionID.Valid || src.ExtensionID.Int64 != ext.ID {
		t.Fatalf("source extension ID = %+v, want %d", src.ExtensionID, ext.ID)
	}
	if src.PackageName != ext.PackageName {
		t.Fatalf("source package name = %q, want %q", src.PackageName, ext.PackageName)
	}
	if !src.LegacySourceID.Valid || src.LegacySourceID.Int64 != ext.SourceID {
		t.Fatalf("source variant ID = %+v, want %d", src.LegacySourceID, ext.SourceID)
	}
	if src.ExtensionRemovedAt.Valid {
		t.Fatalf("source still marked as removed: %v", src.ExtensionRemovedAt.Time)
	}
	if count := f.int(`SELECT COUNT(*) FROM media WHERE external_id = '/same-work'`); count != 1 {
		t.Fatalf("library now has %d duplicate media rows for the imported work, want 1", count)
	}
}


func TestForSourceDoesNotGuessPackageLessImportedSource(t *testing.T) {
	f := newFixture(t)
	ext := f.exts["src.a"]
	ext.SourceID = 42002

	f.exec(`INSERT INTO media (id, extension_name, external_id, content_type, title, added_at)
		VALUES (9000, 'Unavailable Source #42002', '/same-work', 'manga', 'Saved Work', CURRENT_TIMESTAMP)`)
	f.exec(`INSERT INTO media_sources
		(id, media_id, kind, extension_id, extension_name, package_name, external_id, title,
		 priority, extension_removed_at, legacy_source_id)
		VALUES (9001, 9000, 'extension', NULL, 'Unavailable Source #42002', '', '/same-work',
		        'Saved Work', 0, CURRENT_TIMESTAMP, 42002)`)

	// A matching numeric source ID is not enough to determine which repository owned
	// this imported row. Keep it detached and create a source for the selected extension.
	m, src, err := f.store.ForSource(f.ctx, titles.Listing{
		Extension: ext, ExternalID: "/same-work", Title: "Saved Work", WithDetails: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.ID == 9000 || src.ID == 9001 {
		t.Fatalf("package-less imported source was guessed: media=%d source=%d", m.ID, src.ID)
	}
	var extensionID sql.NullInt64
	var packageName string
	var removedAt sql.NullTime
	if err := f.db.QueryRowContext(f.ctx,
		"SELECT extension_id, package_name, extension_removed_at FROM media_sources WHERE id = 9001",
	).Scan(&extensionID, &packageName, &removedAt); err != nil {
		t.Fatal(err)
	}
	if extensionID.Valid || packageName != "" || !removedAt.Valid {
		t.Fatalf("ambiguous historical source was modified: extension=%+v package=%q removedAt=%+v",
			extensionID, packageName, removedAt)
	}
}

func installTitleWriteCounters(f *fixture) {
	f.exec(`CREATE TABLE title_write_counts (table_name TEXT NOT NULL)`)
	f.exec(`CREATE TRIGGER count_media_source_updates AFTER UPDATE ON media_sources BEGIN
		INSERT INTO title_write_counts (table_name) VALUES ('media_sources');
	END`)
	f.exec(`CREATE TRIGGER count_media_updates AFTER UPDATE ON media BEGIN
		INSERT INTO title_write_counts (table_name) VALUES ('media');
	END`)
}

func TestForSourcesSkipsWritesForUnchangedSearchListings(t *testing.T) {
	f := newFixture(t)
	listing := titles.Listing{
		Extension: f.exts["src.a"],
		ExternalID: "/unchanged-search-result",
		Title: "Unchanged Search Result",
		CoverURL: "https://example.test/cover.jpg",
	}
	if _, _, err := f.store.ForSource(f.ctx, listing); err != nil {
		t.Fatal(err)
	}
	installTitleWriteCounters(f)

	found, err := f.store.ForSources(f.ctx, []titles.Listing{listing})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].Title.Title != listing.Title {
		t.Fatalf("ForSources result = %+v, want existing title %q", found, listing.Title)
	}
	if got := f.int(`SELECT COUNT(*) FROM title_write_counts`); got != 0 {
		t.Fatalf("unchanged search result caused %d SQLite writes, want 0", got)
	}
}

func TestForSourcesStillWritesWhenSearchListingChanges(t *testing.T) {
	f := newFixture(t)
	listing := titles.Listing{
		Extension: f.exts["src.a"],
		ExternalID: "/changed-search-result",
		Title: "Before",
		CoverURL: "https://example.test/before.jpg",
	}
	if _, _, err := f.store.ForSource(f.ctx, listing); err != nil {
		t.Fatal(err)
	}
	installTitleWriteCounters(f)

	listing.Title = "After"
	found, err := f.store.ForSources(f.ctx, []titles.Listing{listing})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].Title.Title != "After" {
		t.Fatalf("ForSources result = %+v, want updated title", found)
	}
	if got := f.int(`SELECT COUNT(*) FROM title_write_counts WHERE table_name = 'media_sources'`); got != 1 {
		t.Fatalf("media_sources update count = %d, want 1", got)
	}
	// Updating media_sources fires title_source_mirror_update, which mirrors
	// the active source identity onto media. applyListing then updates the
	// listing fields on media itself, so two media UPDATEs are expected.
	if got := f.int(`SELECT COUNT(*) FROM title_write_counts WHERE table_name = 'media'`); got != 2 {
		t.Fatalf("media update count = %d, want 2 (source mirror + listing)", got)
	}
}


func TestForSourceBindsLegacyRowToSelectedLanguageAndRefreshesActiveDetails(t *testing.T) {
	f := newFixture(t)
	english := f.exts["src.a"]
	english.SourceID = 11001
	english.Lang = "en"

	_, source, err := f.store.ForSource(f.ctx, titles.Listing{
		Extension: english,
		ExternalID: "/same-work",
		Title: "English title",
		Description: "English description",
		WithDetails: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !source.LegacySourceID.Valid || source.LegacySourceID.Int64 != 11001 {
		t.Fatalf("initial source identity = %+v, want English source ID 11001", source.LegacySourceID)
	}

	// Simulate a library row imported before its language SourceID was stored.
	f.exec("UPDATE media_sources SET legacy_source_id = NULL WHERE id = ?", source.ID)

	portuguese := english
	portuguese.SourceID = 22002
	portuguese.Lang = "pt-br"
	updated, selected, err := f.store.ForSource(f.ctx, titles.Listing{
		Extension: portuguese,
		ExternalID: "/same-work",
		Title: "Título em português",
		Description: "Descrição em português",
		WithDetails: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if selected.ID != source.ID || selected.MediaID != updated.ID {
		t.Fatalf("selected source/media changed unexpectedly: source=%d media=%d, original source=%d", selected.ID, selected.MediaID, source.ID)
	}
	if !selected.LegacySourceID.Valid || selected.LegacySourceID.Int64 != 22002 {
		t.Fatalf("selected legacy source identity = %+v, want PT-BR source ID 22002", selected.LegacySourceID)
	}
	if updated.Title != "Título em português" || !updated.Description.Valid || updated.Description.String != "Descrição em português" {
		t.Fatalf("active title details were not refreshed from PT-BR: title=%q description=%+v", updated.Title, updated.Description)
	}
}
