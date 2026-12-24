// Package titles keeps titles and their ordered sources; the first source is the active one.
package titles

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"tsunagu/backend/internal/db/sqlcgen"
)

// Listing is what a source says about one of its entries.
type Listing struct {
	Extension   sqlcgen.Extension
	ExternalID  string
	Title       string
	CoverURL    string
	Description string
	Status      string
	Author      string
	Artist      string
	// WithDetails is set when the listing came from the source's details call rather than a search.
	WithDetails bool
}

// Key is how Moku Sync names a source's entry: the same format it has always used for titles.
func Key(packageName, externalID string) string {
	return packageName + "\x1f" + externalID
}

var (
	ErrNotFound     = errors.New("not found")
	ErrLastSource   = errors.New("a title needs at least one source; delete the title instead")
	ErrWrongSources = errors.New("the order must list each of the title's sources exactly once")
	ErrSameTitle    = errors.New("a title can't be merged into itself")
	ErrKindMismatch = errors.New("titles of different content types can't share sources")
	// ErrDifferentWorks refuses to merge titles matched to different metadata entries, unless forced.
	ErrDifferentWorks = errors.New("these titles are matched to different works")
)

func nullString(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }

func ForSource(ctx context.Context, q *sqlcgen.Queries, l Listing) (sqlcgen.Medium, sqlcgen.MediaSource, error) {
	src, err := q.GetMediaSourceByExtensionID(ctx, sqlcgen.GetMediaSourceByExtensionIDParams{
		ExtensionID: l.Extension.ID, ExternalID: l.ExternalID, LegacySourceID: l.Extension.SourceID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		// Imported Mihon/MangaDex rows may have no local extension_id. Relink only
		// through the retained legacy package/source identity, never by a guessed repo.
		src, err = q.GetMediaSourceByExtensionIdentity(ctx, sqlcgen.GetMediaSourceByExtensionIdentityParams{
			ExtensionID: l.Extension.ID, ExternalID: l.ExternalID, LegacySourceID: l.Extension.SourceID,
		})
	}
	if errors.Is(err, sql.ErrNoRows) {
		return create(ctx, q, l)
	}
	if err != nil {
		return sqlcgen.Medium{}, src, fmt.Errorf("look up source %s/%s: %w", l.Extension.PackageName, l.ExternalID, err)
	}
	oldName := src.Title
	if sourceListingNeedsUpdate(src, l) {
		if src, err = q.UpdateMediaSourceListing(ctx, sqlcgen.UpdateMediaSourceListingParams{
			ExtensionID: sql.NullInt64{Int64: l.Extension.ID, Valid: true},
			ExtensionName: l.Extension.Name, PackageName: l.Extension.PackageName,
			Title: l.Title, CoverUrl: nullString(l.CoverURL),
			Description: nullString(l.Description), Status: nullString(l.Status),
			Author: nullString(l.Author), Artist: nullString(l.Artist),
			LegacySourceID: sql.NullInt64{Int64: l.Extension.SourceID, Valid: l.Extension.SourceID != 0},
			ID: src.ID,
		}); err != nil {
			return sqlcgen.Medium{}, src, fmt.Errorf("update source %d: %w", src.ID, err)
		}
		if src.Title != oldName {
			if err := recordSourceName(ctx, q, src); err != nil {
				return sqlcgen.Medium{}, src, err
			}
		}
	}

	m, err := q.GetMedia(ctx, src.MediaID)
	if err != nil {
		return sqlcgen.Medium{}, src, err
	}
	if src.Priority != 0 || !mediaListingNeedsUpdate(m, l) {
		return m, src, nil
	}
	m, err = applyListing(ctx, q, src.MediaID, l)
	return m, src, err
}


func nullableStringNeedsUpdate(current sql.NullString, incoming string) bool {
	return incoming != "" && (!current.Valid || current.String != incoming)
}

// sourceListingNeedsUpdate mirrors UpdateMediaSourceListing's COALESCE rules,
// so empty source fields do not erase metadata already stored in the database.
func sourceListingNeedsUpdate(src sqlcgen.MediaSource, listing Listing) bool {
	if !src.ExtensionID.Valid || src.ExtensionID.Int64 != listing.Extension.ID ||
		src.ExtensionName != listing.Extension.Name ||
		(src.PackageName != listing.Extension.PackageName && listing.Extension.PackageName != "") ||
		(src.Title != listing.Title && listing.Title != "") ||
		nullableStringNeedsUpdate(src.CoverUrl, listing.CoverURL) ||
		nullableStringNeedsUpdate(src.Description, listing.Description) ||
		nullableStringNeedsUpdate(src.Status, listing.Status) ||
		nullableStringNeedsUpdate(src.Author, listing.Author) ||
		nullableStringNeedsUpdate(src.Artist, listing.Artist) ||
		src.ExtensionRemovedAt.Valid {
		return true
	}
	return !src.LegacySourceID.Valid && listing.Extension.SourceID != 0
}

// mediaListingNeedsUpdate mirrors UpdateMediaBare/UpdateMediaDetails. The
// active title is updated only when the source actually changes its listing.
func mediaListingNeedsUpdate(media sqlcgen.Medium, listing Listing) bool {
	if listing.Title != "" && media.Title != listing.Title {
		return true
	}
	if nullableStringNeedsUpdate(media.CoverPath, listing.CoverURL) {
		return true
	}
	if !listing.WithDetails {
		return false
	}
	if !media.DetailsFetchedAt.Valid {
		return true
	}
	return nullableStringNeedsUpdate(media.Description, listing.Description) ||
		nullableStringNeedsUpdate(media.Status, listing.Status) ||
		nullableStringNeedsUpdate(media.Author, listing.Author) ||
		nullableStringNeedsUpdate(media.Artist, listing.Artist)
}

// create makes a title from an entry no title has yet, with the entry as its only source.
func create(ctx context.Context, q *sqlcgen.Queries, l Listing) (sqlcgen.Medium, sqlcgen.MediaSource, error) {
	key, err := freeKey(ctx, q, Key(l.Extension.PackageName, l.ExternalID))
	if err != nil {
		return sqlcgen.Medium{}, sqlcgen.MediaSource{}, err
	}
	// A different language variant of the same package entry is another source of
	// the same title, not a duplicate library row. Reuse the existing media record
	// and keep each chapter list attached to its own language-specific source row.
	existing, lookupErr := q.GetMediaByExtensionID(ctx, sqlcgen.GetMediaByExtensionIDParams{
		ExtensionID: l.Extension.ID,
		ExternalID:  l.ExternalID,
		// Zero deliberately matches any variant; exact source identity was already
		// checked by ForSource before it called create.
		LegacySourceID: 0,
	})
	if lookupErr == nil {
		priority, priorityErr := q.NextMediaSourcePriority(ctx, existing.ID)
		if priorityErr != nil {
			return sqlcgen.Medium{}, sqlcgen.MediaSource{}, fmt.Errorf("get next source priority for title %d: %w", existing.ID, priorityErr)
		}
		src, createErr := q.CreateMediaSource(ctx, sourceParams(existing.ID, l, priority))
		if createErr != nil {
			return existing, src, fmt.Errorf("attach language variant %s/%d to title %d: %w", l.Extension.PackageName, l.Extension.SourceID, existing.ID, createErr)
		}
		return existing, src, recordSourceName(ctx, q, src)
	}
	if !errors.Is(lookupErr, sql.ErrNoRows) {
		return sqlcgen.Medium{}, sqlcgen.MediaSource{}, fmt.Errorf("look up title for %s/%s: %w", l.Extension.PackageName, l.ExternalID, lookupErr)
	}

	m, err := q.InsertSourceMedia(ctx, sqlcgen.InsertSourceMediaParams{
		ExtensionID:   sql.NullInt64{Int64: l.Extension.ID, Valid: true},
		ExtensionName: l.Extension.Name,
		ExternalID:    l.ExternalID,
		ContentType:   l.Extension.ContentType,
		Title:         l.Title,
		CoverPath:     nullString(l.CoverURL),
		Description:   nullString(l.Description),
		Status:        nullString(l.Status),
		Author:        nullString(l.Author),
		Artist:        nullString(l.Artist),
		WithDetails:   l.WithDetails,
		SyncKey:       nullString(key),
	})
	if err != nil {
		return m, sqlcgen.MediaSource{}, fmt.Errorf("create title for %s/%s: %w", l.Extension.PackageName, l.ExternalID, err)
	}
	src, err := q.CreateMediaSource(ctx, sourceParams(m.ID, l, 0))
	if err != nil {
		return m, src, fmt.Errorf("attach source to new title %d: %w", m.ID, err)
	}
	return m, src, recordSourceName(ctx, q, src)
}

func sourceParams(mediaID int64, l Listing, priority int64) sqlcgen.CreateMediaSourceParams {
	return sqlcgen.CreateMediaSourceParams{
		MediaID:       mediaID,
		Kind:          "extension",
		ExtensionID:   sql.NullInt64{Int64: l.Extension.ID, Valid: true},
		ExtensionName: l.Extension.Name,
		PackageName:   l.Extension.PackageName,
		ExternalID:    l.ExternalID,
		Title:         l.Title,
		CoverUrl:      nullString(l.CoverURL),
		Description:   nullString(l.Description),
		Status:        nullString(l.Status),
		Author:        nullString(l.Author),
		Artist:        nullString(l.Artist),
		Priority:      priority,
        LegacySourceID: sql.NullInt64{Int64: l.Extension.SourceID, Valid: l.Extension.SourceID != 0},
	}
}

func freeKey(ctx context.Context, q *sqlcgen.Queries, key string) (string, error) {
	taken, err := q.SyncKeyTaken(ctx, sql.NullString{String: key, Valid: true})
	if err != nil {
		return "", fmt.Errorf("check sync key: %w", err)
	}
	if taken {
		return "", nil
	}
	return key, nil
}

func applyListing(ctx context.Context, q *sqlcgen.Queries, mediaID int64, l Listing) (sqlcgen.Medium, error) {
	if l.WithDetails {
		m, err := q.UpdateMediaDetails(ctx, sqlcgen.UpdateMediaDetailsParams{
			Title: l.Title, CoverPath: nullString(l.CoverURL), Description: nullString(l.Description),
			Status: nullString(l.Status), Author: nullString(l.Author), Artist: nullString(l.Artist), ID: mediaID,
		})
		if err != nil {
			return m, fmt.Errorf("update title %d: %w", mediaID, err)
		}
		return m, nil
	}
	m, err := q.UpdateMediaBare(ctx, sqlcgen.UpdateMediaBareParams{Title: l.Title, CoverPath: nullString(l.CoverURL), ID: mediaID})
	if err != nil {
		return m, fmt.Errorf("update title %d: %w", mediaID, err)
	}
	return m, nil
}

// EnsureLocalSource returns a local-library title's source, creating it if the title has none yet.
func EnsureLocalSource(ctx context.Context, q *sqlcgen.Queries, m sqlcgen.Medium) (sqlcgen.MediaSource, error) {
	src, err := q.GetLocalMediaSource(ctx, m.ID)
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return src, err
	}
	src, err = q.CreateMediaSource(ctx, sqlcgen.CreateMediaSourceParams{
		MediaID: m.ID, Kind: "local", ExtensionName: m.ExtensionName, ExternalID: m.ExternalID, Title: m.Title,
		Description: m.Description, Status: m.Status, Author: m.Author, Artist: m.Artist,
	})
	if err != nil {
		return src, err
	}
	return src, recordSourceName(ctx, q, src)
}
