package titles

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
)

// Store runs the operations that change a title's sources, each in one transaction.
type Store struct {
	db *sql.DB
}

func New(db *sql.DB) *Store { return &Store{db: db} }

func (s *Store) tx(ctx context.Context, operation string, fn func(*sql.Tx, *sqlcgen.Queries) error) error {
	started := time.Now()
	var beginDuration, bodyDuration, commitDuration time.Duration
	status := "success"
	defer func() {
		total := time.Since(started)
		if status != "success" || total >= 100*time.Millisecond ||
			beginDuration >= 50*time.Millisecond || bodyDuration >= 100*time.Millisecond ||
			commitDuration >= 50*time.Millisecond {
			log.Printf("sqlite_tx_perf subsystem=titles operation=%s status=%s begin_ms=%d body_ms=%d commit_ms=%d total_ms=%d",
				operation, status, beginDuration.Milliseconds(), bodyDuration.Milliseconds(),
				commitDuration.Milliseconds(), total.Milliseconds())
		}
	}()

	beginStarted := time.Now()
	tx, err := s.db.BeginTx(ctx, nil)
	beginDuration = time.Since(beginStarted)
	if err != nil {
		status = "begin_error"
		return err
	}
	defer tx.Rollback()

	bodyStarted := time.Now()
	if err := fn(tx, sqlcgen.New(tx)); err != nil {
		bodyDuration = time.Since(bodyStarted)
		status = "body_error"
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
	return nil
}


func (s *Store) readUnchangedListings(ctx context.Context, listings []Listing) ([]Found, bool, error) {
	if len(listings) == 0 {
		return []Found{}, true, nil
	}
	q := sqlcgen.New(s.db)
	sources := make([]sqlcgen.MediaSource, len(listings))
	mediaIDs := make([]int64, 0, len(listings))
	for i, listing := range listings {
		src, err := q.GetMediaSourceByExtensionID(ctx, sqlcgen.GetMediaSourceByExtensionIDParams{
			ExtensionID: listing.Extension.ID,
			ExternalID: listing.ExternalID,
			LegacySourceID: listing.Extension.SourceID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("check unchanged source %s/%s: %w", listing.Extension.PackageName, listing.ExternalID, err)
		}
		if sourceListingNeedsUpdate(src, listing) {
			return nil, false, nil
		}
		sources[i] = src
		mediaIDs = append(mediaIDs, src.MediaID)
	}

	mediaRows, err := q.ListMediaByIDs(ctx, mediaIDs)
	if err != nil {
		return nil, false, fmt.Errorf("read unchanged source titles: %w", err)
	}
	mediaByID := make(map[int64]sqlcgen.Medium, len(mediaRows))
	for _, media := range mediaRows {
		mediaByID[media.ID] = media
	}

	found := make([]Found, len(listings))
	for i, src := range sources {
		media, ok := mediaByID[src.MediaID]
		if !ok || (src.Priority == 0 && mediaListingNeedsUpdate(media, listings[i])) {
			return nil, false, nil
		}
		found[i] = Found{Title: media, Source: src}
	}
	return found, true, nil
}

// Found is one entry's title and source, from ForSources.
type Found struct {
	Title  sqlcgen.Medium
	Source sqlcgen.MediaSource
}

// ForSource is ForSource in a transaction of its own.
func (s *Store) ForSource(ctx context.Context, l Listing) (sqlcgen.Medium, sqlcgen.MediaSource, error) {
	found, err := s.ForSources(ctx, []Listing{l})
	if err != nil {
		return sqlcgen.Medium{}, sqlcgen.MediaSource{}, err
	}
	return found[0].Title, found[0].Source, nil
}

// ForSources runs ForSource for several entries, like a page of search results, in one transaction.
func (s *Store) ForSources(ctx context.Context, listings []Listing) ([]Found, error) {
	// Search and Popular often revisit the same source pages. A read-only
	// fast path avoids opening an IMMEDIATE SQLite transaction or rewriting
	// every media/source row when the source has returned identical data.
	if unchanged, ok, err := s.readUnchangedListings(ctx, listings); err != nil {
		return nil, err
	} else if ok {
		return unchanged, nil
	}

	run := func() ([]Found, error) {
		out := make([]Found, len(listings))
		err := s.tx(ctx, "ForSources", func(_ *sql.Tx, q *sqlcgen.Queries) error {
			for i, l := range listings {
				m, src, err := ForSource(ctx, q, l)
				if err != nil {
					return err
				}
				out[i] = Found{m, src}
			}
			return nil
		})
		return out, err
	}
	out, err := run()
	if db.IsUniqueViolation(err) {
		// Another request created one of these titles first; it's there now.
		out, err = run()
	}
	return out, err
}

func sourceIdentityNeedsUpdate(existing sqlcgen.MediaSource, extension sqlcgen.Extension) bool {
	if !existing.ExtensionID.Valid || existing.ExtensionID.Int64 != extension.ID {
		return true
	}
	// An imported/legacy source can already point to this extension row while
	// lacking the language-specific source ID. Persist the explicit variant
	// before chapter synchronization, or the backend will use the preferred
	// variant (commonly English) for the newly selected Portuguese source.
	return extension.SourceID > 0 &&
		(!existing.LegacySourceID.Valid || existing.LegacySourceID.Int64 != extension.SourceID)
}

func (s *Store) Attach(ctx context.Context, mediaID int64, l Listing, force bool) (src sqlcgen.MediaSource, err error) {
	err = s.tx(ctx, "Attach", func(tx *sql.Tx, q *sqlcgen.Queries) error {
		title, err := q.GetMedia(ctx, mediaID)
		if err != nil {
			return fmt.Errorf("title %d: %w", mediaID, ErrNotFound)
		}
		if l.Extension.ContentType != title.ContentType {
			return ErrKindMismatch
		}
		existing, err := q.GetMediaSourceByExtensionID(ctx, sqlcgen.GetMediaSourceByExtensionIDParams{
			ExtensionID: l.Extension.ID, ExternalID: l.ExternalID, LegacySourceID: l.Extension.SourceID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			existing, err = q.GetMediaSourceByExtensionIdentity(ctx, sqlcgen.GetMediaSourceByExtensionIdentityParams{
				ExtensionID: l.Extension.ID, ExternalID: l.ExternalID, LegacySourceID: l.Extension.SourceID,
			})
		}
		switch {
		case err == nil && existing.MediaID == mediaID:
			if sourceIdentityNeedsUpdate(existing, l.Extension) {
				existing, err = q.UpdateMediaSourceListing(ctx, sqlcgen.UpdateMediaSourceListingParams{
					ExtensionID: sql.NullInt64{Int64: l.Extension.ID, Valid: true},
					ExtensionName: l.Extension.Name, PackageName: l.Extension.PackageName,
					Title: l.Title, CoverUrl: nullString(l.CoverURL), Description: nullString(l.Description),
					Status: nullString(l.Status), Author: nullString(l.Author), Artist: nullString(l.Artist),
					LegacySourceID: sql.NullInt64{Int64: l.Extension.SourceID, Valid: l.Extension.SourceID != 0},
					ID: existing.ID,
				})
				if err != nil { return err }
			}
			src = existing
			return nil
		case err == nil:
			if sourceIdentityNeedsUpdate(existing, l.Extension) {
				existing, err = q.UpdateMediaSourceListing(ctx, sqlcgen.UpdateMediaSourceListingParams{
					ExtensionID: sql.NullInt64{Int64: l.Extension.ID, Valid: true},
					ExtensionName: l.Extension.Name, PackageName: l.Extension.PackageName,
					Title: l.Title, CoverUrl: nullString(l.CoverURL), Description: nullString(l.Description),
					Status: nullString(l.Status), Author: nullString(l.Author), Artist: nullString(l.Artist),
					LegacySourceID: sql.NullInt64{Int64: l.Extension.SourceID, Valid: l.Extension.SourceID != 0},
					ID: existing.ID,
				})
				if err != nil { return err }
			}
			if err := merge(ctx, tx, mediaID, existing.MediaID, force); err != nil {
				return err
			}
			src, err = q.GetMediaSource(ctx, existing.ID)
			return err
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("look up source: %w", err)
		}
		next, err := q.NextMediaSourcePriority(ctx, mediaID)
		if err != nil {
			return err
		}
		if src, err = q.CreateMediaSource(ctx, sourceParams(mediaID, l, next)); err != nil {
			return err
		}
		return recordSourceName(ctx, q, src)
	})
	return src, err
}

func (s *Store) SetActive(ctx context.Context, sourceID int64) (mediaID int64, err error) {
	err = s.tx(ctx, "SetActive", func(_ *sql.Tx, q *sqlcgen.Queries) error {
		src, err := q.GetMediaSource(ctx, sourceID)
		if err != nil {
			return fmt.Errorf("source %d: %w", sourceID, ErrNotFound)
		}
		mediaID = src.MediaID
		sources, err := q.ListMediaSources(ctx, src.MediaID)
		if err != nil {
			return err
		}
		return setOrder(ctx, q, append([]int64{sourceID}, without(sources, sourceID)...))
	})
	return mediaID, err
}

// setOrder moves sources aside first since priorities are unique per title.
func setOrder(ctx context.Context, q *sqlcgen.Queries, order []int64) error {
	for i, id := range order {
		if err := q.SetMediaSourcePriority(ctx, sqlcgen.SetMediaSourcePriorityParams{Priority: int64(len(order) + i), ID: id}); err != nil {
			return err
		}
	}
	for i, id := range order {
		if err := q.SetMediaSourcePriority(ctx, sqlcgen.SetMediaSourcePriorityParams{Priority: int64(i), ID: id}); err != nil {
			return err
		}
	}
	return nil
}

func without(sources []sqlcgen.MediaSource, id int64) []int64 {
	out := make([]int64, 0, len(sources))
	for _, s := range sources {
		if s.ID != id {
			out = append(out, s.ID)
		}
	}
	return out
}

// Reorder sets the order of a title's sources; the first becomes active.
func (s *Store) Reorder(ctx context.Context, mediaID int64, order []int64) error {
	return s.tx(ctx, "Reorder", func(_ *sql.Tx, q *sqlcgen.Queries) error {
		sources, err := q.ListMediaSources(ctx, mediaID)
		if err != nil {
			return err
		}
		if len(order) != len(sources) {
			return ErrWrongSources
		}
		have := make(map[int64]bool, len(sources))
		for _, src := range sources {
			have[src.ID] = true
		}
		for _, id := range order {
			if !have[id] {
				return ErrWrongSources
			}
			delete(have, id)
		}
		return setOrder(ctx, q, order)
	})
}

// DeleteDownloads removes the downloaded files and download rows of the given chapters.
type DeleteDownloads func(ctx context.Context, chapterIDs []int64) error

// Remove detaches a source from its title, with its chapters, their downloads and reading state.
func (s *Store) Remove(ctx context.Context, sourceID int64, deleteDownloads DeleteDownloads) (mediaID int64, err error) {
	q := sqlcgen.New(s.db)
	src, err := q.GetMediaSource(ctx, sourceID)
	if err != nil {
		return 0, fmt.Errorf("source %d: %w", sourceID, ErrNotFound)
	}
	sources, err := q.ListMediaSources(ctx, src.MediaID)
	if err != nil {
		return src.MediaID, err
	}
	if len(sources) <= 1 {
		return src.MediaID, ErrLastSource
	}
	// Files first: the rows that say where they are go with the chapters.
	downloaded, err := q.ListDownloadedChapterIDsBySource(ctx, sourceID)
	if err != nil {
		return src.MediaID, err
	}
	if len(downloaded) > 0 {
		if deleteDownloads == nil {
			return src.MediaID, fmt.Errorf("source %d has downloads and nothing to delete them with", sourceID)
		}
		if err := deleteDownloads(ctx, downloaded); err != nil {
			return src.MediaID, fmt.Errorf("delete downloads of source %d: %w", sourceID, err)
		}
	}
	err = s.tx(ctx, "Detach", func(tx *sql.Tx, q *sqlcgen.Queries) error {
		if err := detach(ctx, tx, sourceID); err != nil {
			return err
		}
		return setOrder(ctx, q, without(sources, sourceID))
	})
	return src.MediaID, err
}

// detach deletes download rows first since they don't cascade.
func detach(ctx context.Context, tx sqlcgen.DBTX, sourceID int64) error {
	q := sqlcgen.New(tx)
	src, err := q.GetMediaSource(ctx, sourceID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM downloads WHERE chapter_id IN (SELECT id FROM chapters WHERE source_id = ?)`, sourceID); err != nil {
		return err
	}
	if err := dropAlias(ctx, tx, src); err != nil {
		return err
	}
	return q.DeleteMediaSource(ctx, sourceID)
}

func dropAlias(ctx context.Context, tx sqlcgen.DBTX, src sqlcgen.MediaSource) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM media_sync_aliases WHERE key = ? AND media_id = ?`,
		Key(src.PackageName, src.ExternalID), src.MediaID)
	return err
}

const SplitSuffix = "\x1fsplit"

// SplitKey is deterministic so every device derives the same key for a split.
func SplitKey(from sqlcgen.Medium, src sqlcgen.MediaSource) string {
	k := Key(src.PackageName, src.ExternalID)
	if from.SyncKey.Valid && from.SyncKey.String == k {
		return k + SplitSuffix
	}
	return k
}

func (s *Store) Split(ctx context.Context, sourceID int64) (newTitle sqlcgen.Medium, err error) {
	err = s.tx(ctx, "Split", func(tx *sql.Tx, _ *sqlcgen.Queries) error {
		newTitle, err = split(ctx, tx, sourceID)
		return err
	})
	return newTitle, err
}

// split is Split in the caller's transaction; SplitTx runs it for a split another device made.
func split(ctx context.Context, tx sqlcgen.DBTX, sourceID int64) (sqlcgen.Medium, error) {
	q := sqlcgen.New(tx)
	src, err := q.GetMediaSource(ctx, sourceID)
	if err != nil {
		return sqlcgen.Medium{}, fmt.Errorf("source %d: %w", sourceID, ErrNotFound)
	}
	sources, err := q.ListMediaSources(ctx, src.MediaID)
	if err != nil {
		return sqlcgen.Medium{}, err
	}
	if len(sources) <= 1 {
		return sqlcgen.Medium{}, ErrLastSource
	}
	from, err := q.GetMedia(ctx, src.MediaID)
	if err != nil {
		return sqlcgen.Medium{}, err
	}
	if err := dropAlias(ctx, tx, src); err != nil {
		return sqlcgen.Medium{}, err
	}
	key, err := freeKey(ctx, q, SplitKey(from, src))
	if err != nil {
		return sqlcgen.Medium{}, err
	}
	// Hand off active first, or the split title would collide with this one.
	if _, err := tx.ExecContext(ctx, `UPDATE media_sources SET priority = 1 << 30 WHERE id = ?`, sourceID); err != nil {
		return sqlcgen.Medium{}, err
	}
	if err := setOrder(ctx, q, without(sources, sourceID)); err != nil {
		return sqlcgen.Medium{}, err
	}
	newTitle, err := q.InsertSourceMedia(ctx, sqlcgen.InsertSourceMediaParams{
		ExtensionID:   src.ExtensionID,
		ExtensionName: src.ExtensionName,
		ExternalID:    src.ExternalID,
		ContentType:   from.ContentType,
		Title:         firstNonEmpty(src.Title, from.Title),
		CoverPath:     src.CoverUrl,
		Description:   src.Description,
		Status:        src.Status,
		Author:        src.Author,
		Artist:        src.Artist,
		SyncKey:       nullString(key),
	})
	if err != nil {
		return sqlcgen.Medium{}, fmt.Errorf("create split title: %w", err)
	}
	// The split title is in the library if the title it came from was.
	if _, err := tx.ExecContext(ctx, `UPDATE media SET added_at = ? WHERE id = ?`, from.AddedAt, newTitle.ID); err != nil {
		return sqlcgen.Medium{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE reading_progress SET media_id = ?
		WHERE chapter_id IN (SELECT id FROM chapters WHERE source_id = ?)`, newTitle.ID, sourceID); err != nil {
		return sqlcgen.Medium{}, err
	}
	if err := q.MoveSourceChapters(ctx, sqlcgen.MoveSourceChaptersParams{ToMediaID: newTitle.ID, SourceID: sourceID}); err != nil {
		return sqlcgen.Medium{}, err
	}
	if err := q.MoveMediaSource(ctx, sqlcgen.MoveMediaSourceParams{ToMediaID: newTitle.ID, Priority: 0, ID: sourceID}); err != nil {
		return sqlcgen.Medium{}, err
	}
	if err := q.MoveSourceTitleNames(ctx, sqlcgen.MoveSourceTitleNamesParams{
		ToMediaID: newTitle.ID, SourceID: sql.NullInt64{Int64: sourceID, Valid: true},
	}); err != nil {
		return sqlcgen.Medium{}, err
	}
	// Record the departure so other devices split the source off too.
	if from.SyncKey.Valid {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_dirty (kind, key, field, op, recorded_at)
			VALUES ('title_source', ?, ?, 'remove', CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER))`,
			from.SyncKey.String, Key(src.PackageName, src.ExternalID)); err != nil {
			return sqlcgen.Medium{}, err
		}
	}
	return q.GetMedia(ctx, newTitle.ID)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func (s *Store) Merge(ctx context.Context, intoID, fromID int64, force bool) error {
	return s.tx(ctx, "Merge", func(tx *sql.Tx, _ *sqlcgen.Queries) error {
		return merge(ctx, tx, intoID, fromID, force)
	})
}
