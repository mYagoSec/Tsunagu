package backup_test

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/backup"
	"tsunagu/backend/internal/backup/mihonpb"
	tdb "tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
)

// The import used to write row by row on the request's context: slow, and a
// dropped request left titles half imported. ImportDB commits in batches.
func TestImportDBInBatches(t *testing.T) {
	ctx := context.Background()
	conn, err := tdb.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	q := sqlcgen.New(conn)
	mustCreateExtension(t, q, "com.example.test", 42)

	// A known but uninstalled extension must still identify its source.
	disabled := mustCreateExtension(t, q, "com.example.disabled", 43)
	if _, err := q.MarkExtensionUninstalled(ctx, disabled.ID); err != nil {
		t.Fatal(err)
	}
	// Two repositories can expose the same numeric Mihon Source ID.
	// A .tachibk entry with that ID alone must not be assigned to either one.
	mustCreateExtension(t, q, "com.example.candidate.one", 999)
	mustCreateExtension(t, q, "com.example.candidate.two", 999)

	b := &mihonpb.Backup{
		Categories: []*mihonpb.BackupCategory{
			{Name: "Reading", Order: 9},
			{Name: "Favorites", Order: 2},
		},
		Sources: []*mihonpb.BackupSource{
			{Name: "Legacy Test Source", SourceId: 999},
		},
	}
	const titles = 60 // more than two batches
	for i := 0; i < titles; i++ {
		b.Manga = append(b.Manga, &mihonpb.BackupManga{
			Source:     42,
			Url:        fmt.Sprintf("/manga/%d", i),
			Title:      fmt.Sprintf("Title %d", i),
			Categories: []int64{9, 2},
			Chapters: []*mihonpb.BackupChapter{
				{Url: fmt.Sprintf("/c/%d/1", i), Name: "One", ChapterNumber: 1, Read: true},
				{Url: fmt.Sprintf("/c/%d/2", i), Name: "Two", ChapterNumber: 2},
			},
		})
	}
	b.Manga = append(b.Manga,
		&mihonpb.BackupManga{
			Source: 43, Url: "/disabled/one", Title: "Known but uninstalled",
			Categories: []int64{2},
		},
	)

	author := "Legacy Author"
	description := "Description retained from the backup"
	cover := "https://legacy.example/cover.jpg"
	b.Manga = append(b.Manga, &mihonpb.BackupManga{
		Source:       999,
		Url:          "/legacy/one",
		Title:        "Unavailable Source Entry",
		Author:       &author,
		Description:  &description,
		ThumbnailUrl: &cover,
		Genre:        []string{"Action", "Adventure"},
		DateAdded:    1700000000000,
		Categories:   []int64{9},
		Chapters: []*mihonpb.BackupChapter{
			{Url: "/legacy/one/1", Name: "Preserved Chapter", ChapterNumber: 1, Read: true, Bookmark: true},
		},
	})
	localAuthor := "Local Author"
	localDescription := "Local backup description"
	localCover := "https://local.example/cover.jpg"
	b.Manga = append(b.Manga, &mihonpb.BackupManga{
		Source:       0,
		Url:          "local:manga/local-title",
		Title:        "Local Imported Title",
		Author:       &localAuthor,
		Description:  &localDescription,
		ThumbnailUrl: &localCover,
		DateAdded:    1710000000000,
		Categories:   []int64{2},
	})

	res, err := backup.ImportDB(ctx, conn, b)
	if err != nil {
		t.Fatal(err)
	}
	if res.MangaImported != titles+3 || res.MangaSkipped != 0 || res.CategoriesImported != 2 || len(res.Warnings) != 1 {
		t.Fatalf("result = %+v", res)
	}
	var firstPackage string
	var firstExtensionID sql.NullInt64
	if err := conn.QueryRow(`SELECT s.package_name, s.extension_id
		FROM media_sources s JOIN media m ON m.id = s.media_id
		WHERE m.title = 'Title 0'`).Scan(&firstPackage, &firstExtensionID); err != nil {
		t.Fatal(err)
	}
	if firstPackage != "com.example.test" || !firstExtensionID.Valid {
		t.Fatalf("known source was not imported through its extension: package=%q extension=%+v", firstPackage, firstExtensionID)
	}

	// Ordinary and unavailable-source chapters, reading progress and bookmarks survive.
	var chapters, read, bookmarked int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM chapters`).Scan(&chapters); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(`SELECT COUNT(*) FROM reading_progress WHERE completed = 1`).Scan(&read); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(`SELECT COUNT(*) FROM chapters WHERE bookmarked = 1`).Scan(&bookmarked); err != nil {
		t.Fatal(err)
	}
	if chapters != 2*titles+1 || read != titles+1 || bookmarked != 1 {
		t.Fatalf("chapters = %d, read = %d, bookmarked = %d; want %d, %d, 1",
			chapters, read, bookmarked, 2*titles+1, titles+1)
	}

	// Categories are referenced by BackupCategory.Order, not by their array index.
	var categoryCount int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM media_folders mf
		JOIN folders f ON f.id = mf.folder_id
		JOIN media m ON m.id = mf.media_id
		WHERE m.title = 'Title 0' AND f.name IN ('Reading', 'Favorites')`).Scan(&categoryCount); err != nil {
		t.Fatal(err)
	}
	if categoryCount != 2 {
		t.Fatalf("Title 0 has %d imported categories, want 2", categoryCount)
	}
	if err := conn.QueryRow(`SELECT COUNT(*) FROM media_folders mf
		JOIN folders f ON f.id = mf.folder_id
		JOIN media m ON m.id = mf.media_id
		WHERE m.title = 'Unavailable Source Entry' AND f.name = 'Reading'`).Scan(&categoryCount); err != nil {
		t.Fatal(err)
	}
	if categoryCount != 1 {
		t.Fatalf("unavailable-source title has %d Reading folders, want 1", categoryCount)
	}

	// The orphan is a real library title with its available backup metadata and
	// chapters. Its source identity is retained separately from package_name.
	var mediaID int64
	if err := conn.QueryRow(`SELECT m.id FROM media m
		JOIN media_sources s ON s.media_id = m.id
		WHERE s.legacy_source_id = 999 AND s.external_id = '/legacy/one'`).Scan(&mediaID); err != nil {
		t.Fatal(err)
	}
	var importedTitle string
	var importedCover, importedDescription, importedAuthor sql.NullString
	if err := conn.QueryRow(`SELECT title, cover_path, description, author FROM media WHERE id = ?`, mediaID).
		Scan(&importedTitle, &importedCover, &importedDescription, &importedAuthor); err != nil {
		t.Fatal(err)
	}
	if importedTitle != "Unavailable Source Entry" || importedCover.String != cover ||
		importedDescription.String != description || importedAuthor.String != author {
		t.Fatalf("unavailable-source metadata was not preserved: %q, %+v, %+v, %+v",
			importedTitle, importedCover, importedDescription, importedAuthor)
	}
	if addedAt := scalarCount(t, conn, `SELECT CAST(strftime('%s', added_at) AS INTEGER) FROM media WHERE id = ?`, mediaID); addedAt != 1700000000 {
		t.Fatalf("unavailable-source DateAdded = %d, want 1700000000", addedAt)
	}
	if n := scalarCount(t, conn, `SELECT COUNT(*) FROM media_genres mg JOIN genres g ON g.id = mg.genre_id
		WHERE mg.media_id = ? AND g.name IN ('Action', 'Adventure')`, mediaID); n != 2 {
		t.Fatalf("genres retained = %d, want 2", n)
	}
	var legacyID sql.NullInt64
	var packageName, sourceName string
	var extensionID sql.NullInt64
	var removed sql.NullTime
	if err := conn.QueryRow(`SELECT legacy_source_id, package_name, extension_name, extension_id, extension_removed_at
		FROM media_sources WHERE media_id = ?`, mediaID).
		Scan(&legacyID, &packageName, &sourceName, &extensionID, &removed); err != nil {
		t.Fatal(err)
	}
	if !legacyID.Valid || legacyID.Int64 != 999 || packageName != "" ||
		sourceName != "Legacy Test Source" || extensionID.Valid || !removed.Valid {
		t.Fatalf("unavailable source record = legacy:%+v package:%q name:%q ext:%+v removed:%+v",
			legacyID, packageName, sourceName, extensionID, removed)
	}

	// A known but uninstalled extension is preserved with its real package identity.
	var disabledPackage string
	var disabledInstalled bool
	if err := conn.QueryRow(`SELECT s.package_name, e.installed
		FROM media_sources s JOIN extensions e ON e.id = s.extension_id
		JOIN media m ON m.id = s.media_id WHERE m.title = 'Known but uninstalled'`).
		Scan(&disabledPackage, &disabledInstalled); err != nil {
		t.Fatal(err)
	}
	if disabledPackage != "com.example.disabled" || disabledInstalled {
		t.Fatalf("uninstalled source = %q, installed=%v", disabledPackage, disabledInstalled)
	}

	// Local-source entries keep the same metadata and original library date.
	var localMediaID int64
	var localTitle string
	var localCoverValue, localDescriptionValue, localAuthorValue sql.NullString
	var localDate int
	if err := conn.QueryRow(`SELECT id, title, cover_path, description, author,
		CAST(strftime('%s', added_at) AS INTEGER) FROM media WHERE external_id = 'local:manga/local-title'`).
		Scan(&localMediaID, &localTitle, &localCoverValue, &localDescriptionValue, &localAuthorValue, &localDate); err != nil {
		t.Fatal(err)
	}
	if localTitle != "Local Imported Title" || localCoverValue.String != localCover ||
		localDescriptionValue.String != localDescription || localAuthorValue.String != localAuthor ||
		localDate != 1710000000 {
		t.Fatalf("local title metadata/date = %q, %+v, %+v, %+v, %d",
			localTitle, localCoverValue, localDescriptionValue, localAuthorValue, localDate)
	}
	mustExecBackupImport(t, conn, `UPDATE media SET added_at = datetime(added_at, '+1 day') WHERE id = ?`, localMediaID)
	if got := scalarCount(t, conn, `SELECT CAST(strftime('%s', added_at) AS INTEGER) FROM media WHERE id = ?`, localMediaID); got != 1710086400 {
		t.Fatalf("local date fixture = %d, want 1710086400", got)
	}

	// Re-importing while the source is still absent must update neither the
	// media count nor create a second orphan row.
	againUnavailable, err := backup.ImportDB(ctx, conn, b)
	if err != nil || againUnavailable.MangaImported != titles+3 ||
		againUnavailable.MangaSkipped != 0 || len(againUnavailable.Warnings) != 1 {
		t.Fatalf("re-import without source = %+v, %v", againUnavailable, err)
	}
	if n := scalarCount(t, conn, `SELECT COUNT(*) FROM media WHERE sync_key = ?`,
		"mihon-source:999\x1f/legacy/one"); n != 1 {
		t.Fatalf("re-import without source created %d orphan titles, want 1", n)
	}
	// Re-importing must not reset a library date that changed after the first restore.
	mustExecBackupImport(t, conn, `UPDATE media SET added_at = datetime(added_at, '+1 day') WHERE id = ?`, mediaID)
	updatedDate := scalarCount(t, conn, `SELECT CAST(strftime('%s', added_at) AS INTEGER) FROM media WHERE id = ?`, mediaID)
	if updatedDate != 1700086400 {
		t.Fatalf("test fixture updated date = %d, want 1700086400", updatedDate)
	}

	// Even when an extension later appears with the same numeric Mihon Source
	// ID, the backup did not record its repository/package. Do not attach the
	// preserved title to a potentially unrelated extension.
	returned := mustCreateExtension(t, q, "com.example.returned", 999)
	if returned.SourceID != 999 {
		t.Fatalf("returned extension Source ID = %d, want 999", returned.SourceID)
	}
	var relinkedPackage string
	var relinkedExtensionID, relinkedLegacyID sql.NullInt64
	var relinkedRemoved sql.NullTime
	if err := conn.QueryRow(`SELECT package_name, extension_id, legacy_source_id, extension_relinkedRemoved_at
		FROM media_sources WHERE media_id = ?`, mediaID).
		Scan(&relinkedPackage, &relinkedExtensionID, &relinkedLegacyID, &relinkedRemoved); err != nil {
		t.Fatal(err)
	}
	if relinkedPackage != "" || relinkedExtensionID.Valid ||
		!relinkedLegacyID.Valid || relinkedLegacyID.Int64 != 999 || !relinkedRemoved.Valid {
		t.Fatalf("package-less source was guessed after extension install: package=%q extension=%+v legacy=%+v relinkedRemoved=%+v",
			relinkedPackage, relinkedExtensionID, relinkedLegacyID, relinkedRemoved)
	}

	// Re-importing after the extension appears must reuse the orphan, not
	// create a duplicate title or overwrite its library date.
	again, err := backup.ImportDB(ctx, conn, b)
	if err != nil || again.MangaImported != titles+3 || again.MangaSkipped != 0 ||
		again.CategoriesImported != 0 || len(again.Warnings) != 1 {
		t.Fatalf("second import with ambiguous source origin = %+v, %v", again, err)
	}
	if n := scalarCount(t, conn, `SELECT COUNT(*) FROM media WHERE sync_key = ?`,
		"mihon-source:999\x1f/legacy/one"); n != 1 {
		t.Fatalf("re-import after extension install created %d imported titles, want 1", n)
	}
	if got := scalarCount(t, conn, `SELECT COUNT(*) FROM media_sources
		WHERE media_id = ? AND extension_id IS NULL AND package_name = '' AND legacy_source_id = 999`, mediaID); got != 1 {
		t.Fatalf("ambiguous imported source records = %d, want one preserved orphan", got)
	}
	var mediaCount int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM media`).Scan(&mediaCount); err != nil {
		t.Fatal(err)
	}
	if mediaCount != titles+3 {
		t.Fatalf("media count after re-import = %d, want %d", mediaCount, titles+2)
	}
	if got := scalarCount(t, conn, `SELECT CAST(strftime('%s', added_at) AS INTEGER) FROM media WHERE id = ?`, mediaID); got != 1700086400 {
		t.Fatalf("re-import overwrote existing library date: %d", got)
	}
	if got := scalarCount(t, conn, `SELECT CAST(strftime('%s', added_at) AS INTEGER) FROM media WHERE id = ?`, localMediaID); got != 1710086400 {
		t.Fatalf("re-import overwrote existing local library date: %d", got)
	}
}

func mustExecBackupImport(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func scalarCount(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var value int
	if err := db.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}
