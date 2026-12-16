// This file contains the small set of hand-maintained sqlc helpers used by
// Mihon backup import. Keep matching SQL in this package when regenerating sqlc;
// these helpers intentionally avoid expanding the public generated models.

package sqlcgen

import (
	"context"
	"database/sql"
)

const listExtensionsWithSourceIDForBackup = `
SELECT id, repository_id, package_name, name, version, content_type, lang,
       icon_url, icon_local_path, apk_url, jar_url, jar_path, installed, enabled,
       discovered_at, installed_at, installed_version, needs_update, is_nsfw,
       supports_latest, source_id, base_url
FROM extensions
WHERE source_id != 0
ORDER BY name`

// ListExtensionsWithSourceIDForBackup includes installed and uninstalled extension
// records. An uninstalled extension can still identify a source in an imported backup.
func (q *Queries) ListExtensionsWithSourceIDForBackup(ctx context.Context) ([]Extension, error) {
	rows, err := q.db.QueryContext(ctx, listExtensionsWithSourceIDForBackup)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := []Extension{}
	for rows.Next() {
		var i Extension
		if err := rows.Scan(
			&i.ID, &i.RepositoryID, &i.PackageName, &i.Name, &i.Version, &i.ContentType,
			&i.Lang, &i.IconUrl, &i.IconLocalPath, &i.ApkUrl, &i.JarUrl, &i.JarPath,
			&i.Installed, &i.Enabled, &i.DiscoveredAt, &i.InstalledAt, &i.InstalledVersion,
			&i.NeedsUpdate, &i.IsNsfw, &i.SupportsLatest, &i.SourceID, &i.BaseUrl,
		); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return items, nil
}

const createImportedUnavailableMedia = `
INSERT INTO media (
    extension_id, extension_name, external_id, content_type, title, cover_path,
    description, status, author, artist, details_fetched_at, sync_key
) VALUES (
    NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP, ?
)
RETURNING id, extension_id, extension_name, external_id, content_type, title,
          cover_path, cover_local_path, description, status, author, artist,
          extension_removed_at, added_at, last_viewed_at, details_fetched_at,
          updated_at, chapters_synced_at, cover_override, content_block_rank,
          metadata_search_failed_at, chapters_checked_at, sync_key`

type CreateImportedUnavailableMediaParams struct {
	ExtensionName string
	ExternalID    string
	ContentType   string
	Title         string
	CoverPath     sql.NullString
	Description   sql.NullString
	Status        sql.NullString
	Author        sql.NullString
	Artist        sql.NullString
	SyncKey       sql.NullString
}

// CreateImportedUnavailableMedia stores a library title without pretending its
// missing source is a real installed extension.
func (q *Queries) CreateImportedUnavailableMedia(ctx context.Context, arg CreateImportedUnavailableMediaParams) (Medium, error) {
	row := q.db.QueryRowContext(ctx, createImportedUnavailableMedia,
		arg.ExtensionName, arg.ExternalID, arg.ContentType, arg.Title, arg.CoverPath,
		arg.Description, arg.Status, arg.Author, arg.Artist, arg.SyncKey,
	)
	var i Medium
	err := row.Scan(
		&i.ID, &i.ExtensionID, &i.ExtensionName, &i.ExternalID, &i.ContentType,
		&i.Title, &i.CoverPath, &i.CoverLocalPath, &i.Description, &i.Status,
		&i.Author, &i.Artist, &i.ExtensionRemovedAt, &i.AddedAt, &i.LastViewedAt,
		&i.DetailsFetchedAt, &i.UpdatedAt, &i.ChaptersSyncedAt, &i.CoverOverride,
		&i.ContentBlockRank, &i.MetadataSearchFailedAt, &i.ChaptersCheckedAt, &i.SyncKey,
	)
	return i, err
}

const createImportedUnavailableSource = `
INSERT INTO media_sources (
    media_id, kind, extension_id, extension_name, package_name, external_id,
    title, cover_url, description, status, author, artist, priority,
    extension_removed_at, legacy_source_id
) VALUES (
    ?, 'extension', NULL, ?, '', ?, ?, ?, ?, ?, ?, ?, 0, CURRENT_TIMESTAMP, ?
)
RETURNING id`

type CreateImportedUnavailableSourceParams struct {
	MediaID        int64
	ExtensionName  string
	ExternalID     string
	Title          string
	CoverURL       sql.NullString
	Description    sql.NullString
	Status         sql.NullString
	Author         sql.NullString
	Artist         sql.NullString
	LegacySourceID int64
}

// CreateImportedUnavailableSource retains the original Mihon source ID so a
// later extension installation can relink the source without losing chapters.
func (q *Queries) CreateImportedUnavailableSource(ctx context.Context, arg CreateImportedUnavailableSourceParams) (int64, error) {
	var id int64
	err := q.db.QueryRowContext(ctx, createImportedUnavailableSource,
		arg.MediaID, arg.ExtensionName, arg.ExternalID, arg.Title, arg.CoverURL,
		arg.Description, arg.Status, arg.Author, arg.Artist, arg.LegacySourceID,
	).Scan(&id)
	return id, err
}

const updateImportedMediaDateAdded = `
UPDATE media SET added_at = ? WHERE id = ?`

// UpdateImportedMediaDateAdded restores the library date after AddMediaToLibrary
// has recorded the addition for Moku Sync.
func (q *Queries) UpdateImportedMediaDateAdded(ctx context.Context, dateAdded sql.NullTime, mediaID int64) error {
	// Keep imported dates in SQLite's canonical timestamp format. Passing a
	// time.Time directly makes modernc store Go's String() representation,
	// which SQLite date functions cannot parse reliably.
	var value any
	if dateAdded.Valid {
		value = dateAdded.Time.UTC().Format("2006-01-02 15:04:05.000")
	}
	_, err := q.db.ExecContext(ctx, updateImportedMediaDateAdded, value, mediaID)
	return err
}


const getImportedUnavailableSource = `
SELECT id, media_id
FROM media_sources
WHERE kind = 'extension' AND legacy_source_id = ? AND external_id = ?
ORDER BY id
LIMIT 1`

type GetImportedUnavailableSourceParams struct {
	LegacySourceID int64
	ExternalID     string
}

// GetImportedUnavailableSource makes re-importing a backup idempotent while its
// original extension is still unavailable.
func (q *Queries) GetImportedUnavailableSource(ctx context.Context, arg GetImportedUnavailableSourceParams) (sourceID, mediaID int64, err error) {
	err = q.db.QueryRowContext(ctx, getImportedUnavailableSource, arg.LegacySourceID, arg.ExternalID).Scan(&sourceID, &mediaID)
	return sourceID, mediaID, err
}


const listUnavailableSourcesForBackup = `
SELECT s.media_id, s.legacy_source_id, s.extension_name
FROM media_sources s
JOIN media m ON m.id = s.media_id
WHERE s.kind = 'extension'
  AND s.priority = 0
  AND s.legacy_source_id IS NOT NULL
  AND m.added_at IS NOT NULL
  AND m.content_type != 'anime'
ORDER BY s.media_id
`

type UnavailableSourceForBackup struct {
	MediaID        int64
	LegacySourceID int64
	ExtensionName string
}

// ListUnavailableSourcesForBackup returns the active, unresolved Mihon sources
// that must keep their original source IDs when the library is exported.
func (q *Queries) ListUnavailableSourcesForBackup(ctx context.Context) ([]UnavailableSourceForBackup, error) {
	rows, err := q.db.QueryContext(ctx, listUnavailableSourcesForBackup)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := []UnavailableSourceForBackup{}
	for rows.Next() {
		var item UnavailableSourceForBackup
		if err := rows.Scan(&item.MediaID, &item.LegacySourceID, &item.ExtensionName); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return items, nil
}
