package sqlcgen

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"tsunagu/backend/internal/runtimeid"
)

var (
	ErrExtensionIdentitySchemaUnsupported = errors.New("unsupported extensions identity schema")
	ErrExtensionIdentityRepositoryMismatch = errors.New("extension repository does not match the requested namespace")
)

type extensionIdentitySchemaMode uint8

const (
	extensionIdentityLegacy extensionIdentitySchemaMode = iota
	extensionIdentityRepositoryScoped
)

type extensionIdentitySchemaInfo struct {
	mode         extensionIdentitySchemaMode
	hasRuntimeID bool
}

type extensionIdentityIndex struct {
	name    string
	partial bool
}

// extensionIdentitySchema caches the real SQLite identity contract once per
// Queries instance. Legacy wins while both keys exist, so an interrupted schema
// rebuild never starts accepting duplicate packages prematurely.
func (q *Queries) extensionIdentitySchema(ctx context.Context) (extensionIdentitySchemaInfo, error) {
	q.extensionIdentityMu.Lock()
	defer q.extensionIdentityMu.Unlock()
	if q.extensionIdentityInfoSet {
		return q.extensionIdentityInfo, nil
	}
	info, err := q.inspectExtensionIdentitySchema(ctx)
	if err != nil {
		return extensionIdentitySchemaInfo{}, err
	}
	q.extensionIdentityInfo = info
	q.extensionIdentityInfoSet = true
	return info, nil
}

func (q *Queries) inspectExtensionIdentitySchema(ctx context.Context) (extensionIdentitySchemaInfo, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT name, partial
		FROM pragma_index_list('extensions')
		WHERE "unique" = 1
	`)
	if err != nil {
		return extensionIdentitySchemaInfo{}, fmt.Errorf("inspect extensions identity indexes: %w", err)
	}
	var indexes []extensionIdentityIndex
	for rows.Next() {
		var index extensionIdentityIndex
		var partial int64
		if err := rows.Scan(&index.name, &partial); err != nil {
			_ = rows.Close()
			return extensionIdentitySchemaInfo{}, fmt.Errorf("read extensions identity index: %w", err)
		}
		index.partial = partial != 0
		indexes = append(indexes, index)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return extensionIdentitySchemaInfo{}, fmt.Errorf("iterate extensions identity indexes: %w", err)
	}
	if err := rows.Close(); err != nil {
		return extensionIdentitySchemaInfo{}, fmt.Errorf("close extensions identity indexes: %w", err)
	}

	legacyKey, compositeKey, runtimeIDKey := false, false, false
	for _, index := range indexes {
		columnRows, err := q.db.QueryContext(ctx,
			"SELECT name FROM pragma_index_info(?) ORDER BY seqno", index.name)
		if err != nil {
			return extensionIdentitySchemaInfo{}, fmt.Errorf("inspect extensions index %q: %w", index.name, err)
		}
		var columns []string
		for columnRows.Next() {
			var name string
			if err := columnRows.Scan(&name); err != nil {
				_ = columnRows.Close()
				return extensionIdentitySchemaInfo{}, fmt.Errorf("read extensions index %q: %w", index.name, err)
			}
			columns = append(columns, name)
		}
		if err := columnRows.Err(); err != nil {
			_ = columnRows.Close()
			return extensionIdentitySchemaInfo{}, fmt.Errorf("iterate extensions index %q: %w", index.name, err)
		}
		if err := columnRows.Close(); err != nil {
			return extensionIdentitySchemaInfo{}, fmt.Errorf("close extensions index %q: %w", index.name, err)
		}
		if index.partial {
			continue
		}
		switch strings.Join(columns, "\x1f") {
		case "package_name":
			legacyKey = true
		case "repository_id\x1fpackage_name":
			compositeKey = true
		case "runtime_id":
			runtimeIDKey = true
		}
	}

	var runtimeColumnCount int64
	if err := q.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM pragma_table_info('extensions') WHERE name = 'runtime_id'").
		Scan(&runtimeColumnCount); err != nil {
		return extensionIdentitySchemaInfo{}, fmt.Errorf("inspect extensions runtime_id column: %w", err)
	}
	hasRuntimeID := runtimeColumnCount != 0
	if hasRuntimeID && !runtimeIDKey {
		return extensionIdentitySchemaInfo{}, fmt.Errorf("%w: runtime_id exists without a unique index", ErrExtensionIdentitySchemaUnsupported)
	}

	info := extensionIdentitySchemaInfo{hasRuntimeID: hasRuntimeID}
	switch {
	case legacyKey:
		info.mode = extensionIdentityLegacy
	case compositeKey:
		info.mode = extensionIdentityRepositoryScoped
	default:
		return extensionIdentitySchemaInfo{}, ErrExtensionIdentitySchemaUnsupported
	}
	return info, nil
}

func (q *Queries) validateExtensionRepositoryNamespace(ctx context.Context, repositoryID int64, sideload bool) error {
	var indexURL string
	if err := q.db.QueryRowContext(ctx,
		"SELECT index_url FROM repositories WHERE id = ?", repositoryID).Scan(&indexURL); err != nil {
		return fmt.Errorf("resolve extension repository %d: %w", repositoryID, err)
	}
	isSideload := indexURL == "local:sideload"
	if isSideload != sideload || (!sideload && strings.HasPrefix(indexURL, "local:")) {
		return fmt.Errorf("%w: repository %d has index URL %q", ErrExtensionIdentityRepositoryMismatch, repositoryID, indexURL)
	}
	return nil
}

const extensionReturningColumns = "id, repository_id, package_name, name, version, content_type, lang, " +
	"icon_url, icon_local_path, apk_url, jar_url, jar_path, installed, enabled, discovered_at, installed_at, " +
	"installed_version, needs_update, is_nsfw, supports_latest, source_id, base_url"

type extensionIdentityRowScanner interface {
	Scan(dest ...any) error
}

func scanExtensionIdentityRow(row extensionIdentityRowScanner) (Extension, error) {
	var extension Extension
	err := row.Scan(
		&extension.ID, &extension.RepositoryID, &extension.PackageName, &extension.Name,
		&extension.Version, &extension.ContentType, &extension.Lang, &extension.IconUrl,
		&extension.IconLocalPath, &extension.ApkUrl, &extension.JarUrl, &extension.JarPath,
		&extension.Installed, &extension.Enabled, &extension.DiscoveredAt, &extension.InstalledAt,
		&extension.InstalledVersion, &extension.NeedsUpdate, &extension.IsNsfw,
		&extension.SupportsLatest, &extension.SourceID, &extension.BaseUrl,
	)
	return extension, err
}

func (q *Queries) upsertExtensionForDetectedSchema(ctx context.Context, arg UpsertExtensionParams) (Extension, error) {
	info, err := q.extensionIdentitySchema(ctx)
	if err != nil {
		return Extension{}, err
	}
	if info.mode == extensionIdentityRepositoryScoped {
		if err := q.validateExtensionRepositoryNamespace(ctx, arg.RepositoryID, false); err != nil {
			return Extension{}, err
		}
	}
	if info.mode == extensionIdentityLegacy && !info.hasRuntimeID {
		row := q.db.QueryRowContext(ctx, upsertExtension,
			arg.RepositoryID, arg.PackageName, arg.Name, arg.Version, arg.ContentType,
			arg.Lang, arg.IconUrl, arg.ApkUrl, arg.JarUrl, arg.IsNsfw)
		return scanExtensionIdentityRow(row)
	}

	columns := "repository_id, package_name, name, version, content_type, lang, icon_url, apk_url, jar_url, is_nsfw"
	values := "?, ?, ?, ?, ?, ?, ?, ?, ?, ?"
	args := []any{arg.RepositoryID, arg.PackageName, arg.Name, arg.Version, arg.ContentType,
		arg.Lang, arg.IconUrl, arg.ApkUrl, arg.JarUrl, arg.IsNsfw}
	if info.hasRuntimeID {
		runtimeID, err := runtimeid.New()
		if err != nil {
			return Extension{}, fmt.Errorf("generate local runtime ID: %w", err)
		}
		columns = "runtime_id, " + columns
		values = "?, " + values
		args = append([]any{runtimeID}, args...)
	}
	conflictTarget := "ON CONFLICT(package_name)"
	where := " WHERE extensions.repository_id = excluded.repository_id" +
		" OR extensions.repository_id IN (SELECT id FROM repositories WHERE index_url = 'local:sideload')"
	if info.mode == extensionIdentityRepositoryScoped {
		conflictTarget = "ON CONFLICT(repository_id, package_name)"
		where = ""
	}
	query := "INSERT INTO extensions (" + columns + ") VALUES (" + values + ") " +
		conflictTarget + " DO UPDATE SET repository_id = excluded.repository_id, " +
		"name = excluded.name, version = excluded.version, content_type = excluded.content_type, " +
		"lang = excluded.lang, icon_url = excluded.icon_url, apk_url = excluded.apk_url, " +
		"jar_url = excluded.jar_url, is_nsfw = excluded.is_nsfw" + where +
		" RETURNING " + extensionReturningColumns
	row := q.db.QueryRowContext(ctx, query, args...)
	return scanExtensionIdentityRow(row)
}

func (q *Queries) upsertSideloadedExtensionForDetectedSchema(ctx context.Context, arg UpsertSideloadedExtensionParams) (Extension, error) {
	info, err := q.extensionIdentitySchema(ctx)
	if err != nil {
		return Extension{}, err
	}
	if info.mode == extensionIdentityRepositoryScoped {
		if err := q.validateExtensionRepositoryNamespace(ctx, arg.RepositoryID, true); err != nil {
			return Extension{}, err
		}
	}
	if info.mode == extensionIdentityLegacy && !info.hasRuntimeID {
		row := q.db.QueryRowContext(ctx, upsertSideloadedExtension,
			arg.RepositoryID, arg.PackageName, arg.Name, arg.Version, arg.ContentType, arg.Lang)
		return scanExtensionIdentityRow(row)
	}

	columns := "repository_id, package_name, name, version, content_type, lang, apk_url"
	values := "?, ?, ?, ?, ?, ?, ''"
	args := []any{arg.RepositoryID, arg.PackageName, arg.Name, arg.Version, arg.ContentType, arg.Lang}
	if info.hasRuntimeID {
		runtimeID, err := runtimeid.New()
		if err != nil {
			return Extension{}, fmt.Errorf("generate local sideload runtime ID: %w", err)
		}
		columns = "runtime_id, " + columns
		values = "?, " + values
		args = append([]any{runtimeID}, args...)
	}
	conflictTarget := "ON CONFLICT(package_name)"
	updates := "repository_id = excluded.repository_id, name = excluded.name, version = excluded.version, " +
		"content_type = excluded.content_type, lang = excluded.lang, apk_url = '', jar_url = NULL"
	if info.mode == extensionIdentityRepositoryScoped {
		conflictTarget = "ON CONFLICT(repository_id, package_name)"
		updates = "name = excluded.name, version = excluded.version, content_type = excluded.content_type, " +
			"lang = excluded.lang, apk_url = '', jar_url = NULL"
	}
	query := "INSERT INTO extensions (" + columns + ") VALUES (" + values + ") " +
		conflictTarget + " DO UPDATE SET " + updates +
		" RETURNING " + extensionReturningColumns
	row := q.db.QueryRowContext(ctx, query, args...)
	return scanExtensionIdentityRow(row)
}
