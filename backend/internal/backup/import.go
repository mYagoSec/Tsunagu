package backup

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"tsunagu/backend/internal/backup/mihonpb"
	"tsunagu/backend/internal/chapternum"
	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/localsource"
	"tsunagu/backend/internal/titlematch"
	"tsunagu/backend/internal/titles"
)

// Mihon's reserved source ID for local manga (LocalSource.ID = 0L).
const localSourceID = 0

type ImportResult struct {
	MangaImported      int
	MangaSkipped       int
	CategoriesImported int
	TrackingImported   int
	Warnings           []string
}

func derefOr(s *string, fallback string) string {
	if s == nil {
		return fallback
	}
	return *s
}

func nullString(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func Import(ctx context.Context, q *sqlcgen.Queries, b *mihonpb.Backup) (ImportResult, error) {
	return importWith(ctx, b, func(fn func(*sqlcgen.Queries) error) error { return fn(q) })
}

// importBatch is how many titles ImportDB commits at a time.
const importBatch = 25

// ImportDB imports in batched transactions so no title is left half imported.
func ImportDB(ctx context.Context, db *sql.DB, b *mihonpb.Backup) (ImportResult, error) {
	q := sqlcgen.New(db)
	return importWith(ctx, b, func(fn func(*sqlcgen.Queries) error) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if err := fn(q.WithTx(tx)); err != nil {
			_ = tx.Rollback()
			return err
		}
		return tx.Commit()
	})
}

func importWith(ctx context.Context, b *mihonpb.Backup, inTx func(func(*sqlcgen.Queries) error) error) (ImportResult, error) {
	var res ImportResult
	var (
		extBySourceID map[int64]sqlcgen.Extension
		accountByType map[string]sqlcgen.TrackerAccount
		catFolderID   map[int64]int64
	)
	err := inTx(func(q *sqlcgen.Queries) error {
		var err error
		extBySourceID, accountByType, catFolderID, err = importSetup(ctx, q, b, &res)
		return err
	})
	if err != nil {
		return res, err
	}
	sourceNameByID := make(map[int64]string, len(b.Sources))
	for _, source := range b.Sources {
		if source != nil && source.SourceId != 0 && source.Name != "" {
			sourceNameByID[source.SourceId] = source.Name
		}
	}

	for start := 0; start < len(b.Manga); start += importBatch {
		end := min(start+importBatch, len(b.Manga))
		batch := ImportResult{}
		err := inTx(func(q *sqlcgen.Queries) error {
			batch = ImportResult{}
			for _, bm := range b.Manga[start:end] {
				if err := importManga(ctx, q, bm, extBySourceID, accountByType, catFolderID, sourceNameByID, &batch); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return res, err
		}
		res.MangaImported += batch.MangaImported
		res.MangaSkipped += batch.MangaSkipped
		res.TrackingImported += batch.TrackingImported
		res.Warnings = append(res.Warnings, batch.Warnings...)
	}
	return res, nil
}

func importSetup(ctx context.Context, q *sqlcgen.Queries, b *mihonpb.Backup, res *ImportResult) (map[int64]sqlcgen.Extension, map[string]sqlcgen.TrackerAccount, map[int64]int64, error) {

	extensions, err := q.ListExtensionsWithSourceIDForBackup(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	extBySourceID := make(map[int64]sqlcgen.Extension, len(extensions))
	ambiguousSourceIDs := make(map[int64]struct{})
	for _, e := range extensions {
		if _, ambiguous := ambiguousSourceIDs[e.SourceID]; ambiguous {
			continue
		}
		if _, duplicate := extBySourceID[e.SourceID]; duplicate {
			delete(extBySourceID, e.SourceID)
			ambiguousSourceIDs[e.SourceID] = struct{}{}
			continue
		}
		extBySourceID[e.SourceID] = e
	}

	accounts, err := q.ListTrackerAccounts(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	accountByType := make(map[string]sqlcgen.TrackerAccount, len(accounts))
	for _, a := range accounts {
		accountByType[a.TrackerType] = a
	}

	catFolderID := make(map[int64]int64, len(b.Categories))
	for _, c := range b.Categories {
		existing, err := q.GetCustomFolderByName(ctx, c.Name)
		if err == nil {
			catFolderID[c.Order] = existing.ID
			continue
		}
		if err != sql.ErrNoRows {
			return nil, nil, nil, err
		}
		created, err := q.CreateFolder(ctx, sqlcgen.CreateFolderParams{Name: c.Name})
		if err != nil {
			return nil, nil, nil, err
		}
		catFolderID[c.Order] = created.ID
		res.CategoriesImported++
	}

	return extBySourceID, accountByType, catFolderID, nil
}

func importManga(ctx context.Context, q *sqlcgen.Queries, bm *mihonpb.BackupManga, extBySourceID map[int64]sqlcgen.Extension, accountByType map[string]sqlcgen.TrackerAccount, catFolderID map[int64]int64, sourceNameByID map[int64]string, res *ImportResult) error {
	var media sqlcgen.Medium
	var source sqlcgen.MediaSource
	restoreAddedDate := false

	if bm.Source == localSourceID {
		ct, ok := localsource.ParseLocalExternalID(bm.Url)
		if !ok {
			res.MangaSkipped++
			res.Warnings = append(res.Warnings, fmt.Sprintf("skipped %q: local-source entry with an unrecognized URL", bm.Title))
			return nil
		}
		existingLocal, lookupErr := q.GetLocalMediaByExternalID(ctx, bm.Url)
		switch {
		case lookupErr == sql.ErrNoRows:
			restoreAddedDate = true
		case lookupErr == nil:
			restoreAddedDate = !existingLocal.AddedAt.Valid
		default:
			return fmt.Errorf("look up local backup entry %q: %w", bm.Title, lookupErr)
		}
		m, err := upsertLocalMedia(ctx, q, ct, bm)
		if err != nil {
			return err
		}
		if source, err = titles.EnsureLocalSource(ctx, q, m); err != nil {
			return err
		}
		media = m
	} else {
		var err error
		sourceName := sourceNameByID[bm.Source]
		if sourceName == "" {
			sourceName = fmt.Sprintf("Unavailable source #%d", bm.Source)
		}

		// A prior .tachibk import has only the numeric Mihon Source ID, not
		// repository/package provenance. Preserve that orphan even if an
		// extension with the same number is installed later; attaching it by
		// number alone can silently move a title to another repository.
		existingSourceID, existingMediaID, lookupErr := q.GetImportedUnavailableSource(ctx,
			sqlcgen.GetImportedUnavailableSourceParams{LegacySourceID: bm.Source, ExternalID: bm.Url})
		switch {
		case lookupErr == nil:
			media, err = q.GetMedia(ctx, existingMediaID)
			if err != nil {
				return err
			}
			source = sqlcgen.MediaSource{
				ID: existingSourceID, MediaID: existingMediaID, Kind: "extension",
				ExtensionName: sourceName, ExternalID: bm.Url, Title: bm.Title,
			}
			restoreAddedDate = !media.AddedAt.Valid
			res.Warnings = append(res.Warnings, fmt.Sprintf(
				"preserved %q with source %q (legacy source ID %d); repository origin is not recorded in the backup, so it remains unassigned",
				bm.Title, sourceName, bm.Source,
			))
		case lookupErr != sql.ErrNoRows:
			return fmt.Errorf("look up preserved Mihon source %d/%s: %w", bm.Source, bm.Url, lookupErr)
		default:
			if ext, ok := extBySourceID[bm.Source]; ok {
				// No prior package-less row exists. A known extension can still
				// receive a fresh import; collisions are excluded in importSetup.
				m, src, err := titles.ForSource(ctx, q, titles.Listing{
					Extension:   ext,
					ExternalID:  bm.Url,
					Title:       bm.Title,
					CoverURL:    derefOr(bm.ThumbnailUrl, ""),
					Description: derefOr(bm.Description, ""),
					Status:      mangaStatusFromInt[bm.Status],
					Author:      derefOr(bm.Author, ""),
					Artist:      derefOr(bm.Artist, ""),
					WithDetails: true,
				})
				if err != nil {
					return err
				}
				media, source = m, src
				restoreAddedDate = !m.AddedAt.Valid
			} else {
				// Keep the library entry even when no unambiguous extension is known.
				syncKey := sql.NullString{}
				if bm.Url != "" {
					syncKey = nullString(fmt.Sprintf("mihon-source:%d\x1f%s", bm.Source, bm.Url))
				}
				media, err = q.CreateImportedUnavailableMedia(ctx, sqlcgen.CreateImportedUnavailableMediaParams{
					ExtensionName: sourceName,
					ExternalID:    bm.Url,
					ContentType:   "manga",
					Title:         bm.Title,
					CoverPath:     nullString(derefOr(bm.ThumbnailUrl, "")),
					Description:   nullString(derefOr(bm.Description, "")),
					Status:        nullString(mangaStatusFromInt[bm.Status]),
					Author:        nullString(derefOr(bm.Author, "")),
					Artist:        nullString(derefOr(bm.Artist, "")),
					SyncKey:       syncKey,
				})
				if err != nil {
					return err
				}
				restoreAddedDate = true
				sourceID, err := q.CreateImportedUnavailableSource(ctx, sqlcgen.CreateImportedUnavailableSourceParams{
					MediaID:        media.ID,
					ExtensionName:  sourceName,
					ExternalID:     bm.Url,
					Title:          bm.Title,
					CoverURL:       nullString(derefOr(bm.ThumbnailUrl, "")),
					Description:    nullString(derefOr(bm.Description, "")),
					Status:         nullString(mangaStatusFromInt[bm.Status]),
					Author:         nullString(derefOr(bm.Author, "")),
					Artist:         nullString(derefOr(bm.Artist, "")),
					LegacySourceID: bm.Source,
				})
				if err != nil {
					return err
				}
				source = sqlcgen.MediaSource{
					ID: sourceID, MediaID: media.ID, Kind: "extension",
					ExtensionName: sourceName, ExternalID: bm.Url, Title: bm.Title,
				}
				normalized := titlematch.Normalize(bm.Title)
				if normalized != "" {
					if err := q.AddTitleName(ctx, sqlcgen.AddTitleNameParams{
						MediaID: media.ID, Name: bm.Title, Normalized: normalized,
						Origin: "source", SourceID: sql.NullInt64{Int64: sourceID, Valid: true},
					}); err != nil {
						return err
					}
				}
				res.Warnings = append(res.Warnings, fmt.Sprintf(
					"preserved %q with unavailable source %q (legacy source ID %d); repository origin is not recorded in the backup, so it remains unassigned",
					bm.Title, sourceName, bm.Source,
				))
			}
		}
	}
	if _, err := q.AddMediaToLibrary(ctx, media.ID); err != nil {
		return err
	}
	if bm.DateAdded > 0 && restoreAddedDate {
		if err := q.UpdateImportedMediaDateAdded(ctx, sql.NullTime{
			Time: time.UnixMilli(bm.DateAdded), Valid: true,
		}, media.ID); err != nil {
			return err
		}
	}
	if len(bm.Genre) > 0 {
		if err := q.ClearGenresForMedia(ctx, media.ID); err != nil {
			return err
		}
		for _, rawGenre := range bm.Genre {
			genreName := strings.TrimSpace(rawGenre)
			if genreName == "" {
				continue
			}
			genre, err := q.CreateGenre(ctx, genreName)
			if err != nil {
				return err
			}
			if err := q.AddGenreToMedia(ctx, sqlcgen.AddGenreToMediaParams{MediaID: media.ID, GenreID: genre.ID}); err != nil {
				return err
			}
		}
	}

	for _, catIdx := range bm.Categories {
		folderID, ok := catFolderID[catIdx]
		if !ok {
			continue
		}
		if err := q.AddMediaToFolder(ctx, sqlcgen.AddMediaToFolderParams{MediaID: media.ID, FolderID: folderID}); err != nil {
			return err
		}
	}

	for _, bc := range bm.Chapters {
		ch, err := q.CreateChapter(ctx, sqlcgen.CreateChapterParams{
			MediaID:     media.ID,
			SourceID:    source.ID,
			ExternalID:  bc.Url,
			Title:       nullString(bc.Name),
			Number:      sql.NullFloat64{Float64: chapternum.Resolve(float64(bc.ChapterNumber), bc.Name), Valid: true},
			UploadedAt:  sql.NullInt64{Int64: bc.DateUpload / 1000, Valid: bc.DateUpload > 0},
			SourceOrder: sql.NullInt64{Int64: bc.SourceOrder, Valid: true},
			Scanlator:   derefOr(bc.Scanlator, ""),
		})
		if err != nil {
			return err
		}
		if bc.Bookmark {
			if _, err := q.SetChapterBookmarked(ctx, sqlcgen.SetChapterBookmarkedParams{
				Bookmarked: true, ID: ch.ID, MediaID: media.ID,
			}); err != nil {
				return err
			}
		}
		if bc.Read {
			if _, err := q.UpsertReadingProgress(ctx, sqlcgen.UpsertReadingProgressParams{
				MediaID:   media.ID,
				ChapterID: ch.ID,
				Progress:  1,
				Completed: true,
			}); err != nil {
				return err
			}
		}
	}

	for _, bt := range bm.Tracking {
		trackerType, ok := trackerSyncIDToKey[bt.SyncId]
		if !ok {
			continue
		}
		acct, ok := accountByType[trackerType]
		if !ok {
			res.Warnings = append(res.Warnings, fmt.Sprintf("%q: not logged into %s, tracking skipped", bm.Title, trackerType))
			continue
		}
		remoteID := ""
		switch {
		case bt.MediaId != 0:
			remoteID = strconv.FormatInt(bt.MediaId, 10)
		case bt.MediaIdInt != 0:
			remoteID = strconv.FormatInt(int64(bt.MediaIdInt), 10)
		}
		if remoteID == "" {
			continue
		}
		if _, err := q.UpsertTrackerLink(ctx, sqlcgen.UpsertTrackerLinkParams{
			MediaID:           media.ID,
			TrackerAccountID:  acct.ID,
			ExternalTrackerID: remoteID,
			LibraryID:         nullString(strconv.FormatInt(bt.LibraryId, 10)),
			TrackerTitle:      bt.Title,
			RemoteUrl:         bt.TrackingUrl,
			Status:            int64(bt.Status),
			LastChapterRead:   float64(bt.LastChapterRead),
			TotalChapters:     int64(bt.TotalChapters),
			Score:             float64(bt.Score),
			Private:           b2i(bt.Private),
			SyncProgress:      true,
		}); err != nil {
			return err
		}
		res.TrackingImported++
	}

	res.MangaImported++
	return nil
}

// NULL extension_id never conflicts in SQLite, so dedupe local rows by external_id.
func upsertLocalMedia(ctx context.Context, q *sqlcgen.Queries, contentType string, bm *mihonpb.BackupManga) (sqlcgen.Medium, error) {
	existing, err := q.GetLocalMediaByExternalID(ctx, bm.Url)
	if err == sql.ErrNoRows {
		existing, err = q.CreateLocalMedia(ctx, sqlcgen.CreateLocalMediaParams{
			ExternalID:  bm.Url,
			ContentType: contentType,
			Title:       bm.Title,
		})
	}
	if err != nil {
		return sqlcgen.Medium{}, err
	}

	// Local entries also carry backup metadata; don't reduce them to a bare title.
	return q.UpdateMediaDetails(ctx, sqlcgen.UpdateMediaDetailsParams{
		Title:       bm.Title,
		CoverPath:   nullString(derefOr(bm.ThumbnailUrl, "")),
		Description: nullString(derefOr(bm.Description, "")),
		Status:      nullString(mangaStatusFromInt[bm.Status]),
		Author:      nullString(derefOr(bm.Author, "")),
		Artist:      nullString(derefOr(bm.Artist, "")),
		ID:          existing.ID,
	})
}
