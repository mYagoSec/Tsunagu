-- name: CreateRepository :one
INSERT INTO repositories (index_url, name, content_type)
VALUES (?, ?, ?)
RETURNING id, index_url, name, content_type, added_at, last_synced_at;

-- name: GetRepository :one
SELECT id, index_url, name, content_type, added_at, last_synced_at FROM repositories WHERE id = ? AND archived_at IS NULL;

-- name: GetRepositoryByURL :one
SELECT id, index_url, name, content_type, added_at, last_synced_at FROM repositories WHERE index_url = ? AND archived_at IS NULL;

-- name: ListRepositories :many
SELECT id, index_url, name, content_type, added_at, last_synced_at FROM repositories WHERE archived_at IS NULL ORDER BY added_at;

-- name: TouchRepositorySync :exec
UPDATE repositories SET last_synced_at = CURRENT_TIMESTAMP WHERE id = ?;

-- name: DeleteRepository :exec
UPDATE repositories SET archived_at = COALESCE(archived_at, CURRENT_TIMESTAMP) WHERE id = ? AND index_url != 'local:sideload';

-- name: UpdateRepositoryName :one
UPDATE repositories SET name = ? WHERE id = ? AND archived_at IS NULL
RETURNING id, index_url, name, content_type, added_at, last_synced_at;
