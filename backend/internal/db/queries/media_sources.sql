-- name: CreateMediaSource :one
INSERT INTO media_sources (media_id, kind, extension_id, extension_name, package_name, external_id, title,
    cover_url, description, status, author, artist, priority, legacy_source_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id, media_id, kind, extension_id, extension_name, package_name, external_id, title, cover_url, description, status, author, artist, priority, added_at, chapters_synced_at, extension_removed_at, legacy_source_id;

-- name: GetMediaSource :one
SELECT id, media_id, kind, extension_id, extension_name, package_name, external_id, title, cover_url, description, status, author, artist, priority, added_at, chapters_synced_at, extension_removed_at, legacy_source_id FROM media_sources WHERE id = ?;

-- name: GetMediaSourceByExtensionID :one
-- Local UI/reader operations already resolved the extension row; don't key this lookup by APK package name.
SELECT s.id, s.media_id, s.kind, s.extension_id, s.extension_name, s.package_name, s.external_id, s.title, s.cover_url, s.description, s.status, s.author, s.artist, s.priority, s.added_at, s.chapters_synced_at, s.extension_removed_at, s.legacy_source_id
FROM media_sources s
JOIN extensions e ON e.id = ? AND e.package_name = s.package_name
JOIN repositories r ON r.id = e.repository_id
WHERE s.kind = 'extension' AND s.extension_id = e.id AND s.external_id = ?
  AND (? = 0 OR s.legacy_source_id = ? OR s.legacy_source_id IS NULL)
  AND (
      s.repository_key IS NULL
      OR s.repository_key = r.repository_key
      OR (r.index_url = 'local:sideload' AND e.apk_url != '')
  )
ORDER BY CASE WHEN s.legacy_source_id = ? THEN 0
              WHEN s.legacy_source_id IS NULL THEN 1 ELSE 2 END,
         s.priority, s.id
LIMIT 1;

-- name: GetMediaSourceByIdentity :one
-- A retained package/source identity can be restored only while that package maps
-- to exactly one extension row and the stored repository snapshot does not conflict.
-- Package-less numeric source IDs are intentionally not used to infer a repository.
SELECT s.id, s.media_id, s.kind, s.extension_id, s.extension_name, s.package_name, s.external_id, s.title, s.cover_url, s.description, s.status, s.author, s.artist, s.priority, s.added_at, s.chapters_synced_at, s.extension_removed_at, s.legacy_source_id FROM media_sources s
WHERE s.kind = 'extension'
  AND s.external_id = ?
  AND s.package_name = ?
  AND (? = 0 OR s.legacy_source_id = ? OR s.legacy_source_id IS NULL)
  AND (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = s.package_name) = 1
  AND (
      s.repository_key IS NULL
      OR s.repository_key = (
          SELECT r.repository_key
          FROM extensions candidate
          JOIN repositories r ON r.id = candidate.repository_id
          WHERE candidate.package_name = s.package_name
      )
  )
  AND EXISTS (
      SELECT 1
      FROM extensions candidate
      JOIN repositories r ON r.id = candidate.repository_id
      WHERE candidate.package_name = s.package_name
        AND (r.index_url != 'local:sideload' OR candidate.apk_url = '')
  )
ORDER BY CASE WHEN s.legacy_source_id = ? THEN 0
              WHEN s.legacy_source_id IS NULL THEN 1
              ELSE 2 END,
         s.priority, s.id
LIMIT 1;

-- name: GetMediaSourceByExtensionIdentity :one
-- Reattach a detached source only when its retained repository snapshot matches
-- the exact extension owner. Unknown provenance is recoverable only while the
-- package still has one possible owner; package-less source IDs are never guessed.
SELECT s.id, s.media_id, s.kind, s.extension_id, s.extension_name, s.package_name, s.external_id, s.title,
       s.cover_url, s.description, s.status, s.author, s.artist, s.priority, s.added_at,
       s.chapters_synced_at, s.extension_removed_at, s.legacy_source_id
FROM media_sources s
JOIN extensions target ON target.id = ?
JOIN repositories target_repo ON target_repo.id = target.repository_id
WHERE s.kind = 'extension'
  AND s.package_name = target.package_name
  AND s.external_id = ?
  AND (? = 0 OR s.legacy_source_id = ? OR s.legacy_source_id IS NULL)
  AND (s.extension_id IS NULL OR s.extension_id = target.id)
  AND (
      (s.repository_key IS NOT NULL AND s.repository_key = target_repo.repository_key)
      OR (
          s.repository_key IS NULL
          AND (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = target.package_name) = 1
      )
  )
  AND (target_repo.index_url != 'local:sideload' OR target.apk_url = '')
ORDER BY CASE WHEN s.legacy_source_id = ? THEN 0
              WHEN s.legacy_source_id IS NULL THEN 1 ELSE 2 END,
         s.priority, s.id
LIMIT 1;

-- name: GetLocalMediaSource :one
SELECT id, media_id, kind, extension_id, extension_name, package_name, external_id, title, cover_url, description, status, author, artist, priority, added_at, chapters_synced_at, extension_removed_at, legacy_source_id FROM media_sources WHERE media_id = ? AND kind = 'local';

-- name: ListMediaSources :many
SELECT id, media_id, kind, extension_id, extension_name, package_name, external_id, title, cover_url, description, status, author, artist, priority, added_at, chapters_synced_at, extension_removed_at, legacy_source_id FROM media_sources WHERE media_id = ? ORDER BY priority, id;

-- name: NextMediaSourcePriority :one
SELECT CAST(COALESCE(MAX(priority) + 1, 0) AS INTEGER) AS next FROM media_sources WHERE media_id = ?;

-- name: SetMediaSourcePriority :exec
UPDATE media_sources SET priority = ? WHERE id = ?;

-- name: UpdateMediaSourceListing :one
-- What the source says about its entry; fields a listing leaves out keep what was there.
UPDATE media_sources SET
    extension_id = COALESCE(sqlc.narg(extension_id), extension_id),
    extension_name = sqlc.arg(extension_name),
    package_name = COALESCE(NULLIF(sqlc.arg(package_name), ''), package_name),
    title       = COALESCE(NULLIF(sqlc.arg(title), ''), title),
    cover_url   = COALESCE(NULLIF(sqlc.narg(cover_url), ''), cover_url),
    description = COALESCE(NULLIF(sqlc.narg(description), ''), description),
    status      = COALESCE(NULLIF(sqlc.narg(status), ''), status),
    author      = COALESCE(NULLIF(sqlc.narg(author), ''), author),
    artist      = COALESCE(NULLIF(sqlc.narg(artist), ''), artist),
    legacy_source_id = COALESCE(legacy_source_id, sqlc.narg(legacy_source_id)),
    extension_removed_at = NULL
WHERE id = sqlc.arg(id)
RETURNING id, media_id, kind, extension_id, extension_name, package_name, external_id, title, cover_url, description, status, author, artist, priority, added_at, chapters_synced_at, extension_removed_at, legacy_source_id;

-- name: MarkMediaSourceChaptersSynced :exec
UPDATE media_sources SET chapters_synced_at = CURRENT_TIMESTAMP WHERE id = ?;

-- name: MoveMediaSource :exec
UPDATE media_sources SET media_id = sqlc.arg(to_media_id), priority = sqlc.arg(priority) WHERE id = sqlc.arg(id);

-- name: DeleteMediaSource :exec
DELETE FROM media_sources WHERE id = ?;

-- name: MarkSourcesExtensionRemoved :exec
UPDATE media_sources SET extension_removed_at = CURRENT_TIMESTAMP
WHERE extension_id = ? AND extension_removed_at IS NULL;

-- name: ListDownloadedChapterIDsBySource :many
SELECT DISTINCT d.chapter_id FROM downloads d JOIN chapters c ON c.id = d.chapter_id WHERE c.source_id = ?;

-- name: MoveSourceChapters :exec
UPDATE chapters SET media_id = sqlc.arg(to_media_id) WHERE source_id = sqlc.arg(source_id);

-- name: AddMediaSyncAlias :exec
INSERT INTO media_sync_aliases (key, media_id) VALUES (?, ?)
ON CONFLICT(key) DO UPDATE SET media_id = excluded.media_id;

-- name: MoveMediaSyncAliases :exec
UPDATE media_sync_aliases SET media_id = sqlc.arg(to_media_id) WHERE media_id = sqlc.arg(from_media_id);

-- name: SyncKeyTaken :one
SELECT CAST(EXISTS (SELECT 1 FROM media WHERE sync_key = sqlc.arg(key))
    OR EXISTS (SELECT 1 FROM media_sync_aliases a WHERE a.key = sqlc.arg(key)) AS BOOLEAN) AS taken;

-- name: ListSourcesOfTitles :many
-- Every source of the given titles in order, with its extension's install state and chapter count.
SELECT s.id, s.media_id, s.kind, s.extension_id,
    COALESCE(v.name, e.name, s.extension_name) AS extension_name,
    s.package_name, s.external_id, s.title, s.cover_url, s.description, s.status, s.author, s.artist,
    s.priority, s.added_at, s.chapters_synced_at, s.extension_removed_at,
    s.legacy_source_id AS legacy_source_id,
    CAST(COALESCE(e.installed AND e.enabled AND (s.legacy_source_id IS NULL OR (v.extension_id IS NOT NULL AND v.available)), FALSE) AS BOOLEAN) AS available,
    CAST((SELECT COUNT(*) FROM chapters c WHERE c.source_id = s.id) AS INTEGER) AS chapter_count,
    COALESCE(v.icon_url, e.icon_url) AS extension_icon_url,
    COALESCE(v.lang, e.lang) AS extension_lang
FROM media_sources s
LEFT JOIN extensions e
  ON e.id = s.extension_id
 AND e.package_name = s.package_name
 AND EXISTS (
     SELECT 1 FROM repositories r
     WHERE r.id = e.repository_id
       AND (
           s.repository_key IS NULL
           OR s.repository_key = r.repository_key
           OR (r.index_url = 'local:sideload' AND e.apk_url != '')
       )
 )
LEFT JOIN extension_source_variants v
  ON v.source_id = s.legacy_source_id
 AND v.package_name = s.package_name
 AND (
     (
         s.repository_key IS NOT NULL
         AND v.repository_key = s.repository_key
         AND (v.extension_id IS NULL OR v.extension_id = e.id)
     )
     OR (
         s.repository_key IS NULL
         AND v.repository_key IS NULL
         AND (
             v.extension_id = e.id
             OR (
                 s.extension_id IS NULL
                 AND v.extension_id = (
                     SELECT candidate.id
                     FROM extensions candidate
                     WHERE candidate.package_name = s.package_name
                 )
                 AND (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = s.package_name) = 1
             )
         )
     )
 )
WHERE s.media_id IN (sqlc.slice('media_ids'))
ORDER BY s.media_id, s.priority;
