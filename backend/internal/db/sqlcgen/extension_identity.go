package sqlcgen

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"tsunagu/backend/internal/runtimeid"
)

var (
	ErrExtensionIdentitySchemaUnsupported = errors.New("unsupported extensions identity schema")
	ErrExtensionIdentityRepositoryMismatch = errors.New("extension repository does not match the requested namespace")
	ErrExtensionRuntimeIDInvalid = errors.New("invalid extension runtime ID")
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

// extensionRuntimeIDColumnAvailable is independent from package identity
// detection: a legacy schema without a unique package index must remain readable.
// A present runtime_id column is trusted only if a complete unique index covers it.
func (q *Queries) extensionRuntimeIDColumnAvailable(ctx context.Context) (bool, error) {
	q.extensionRuntimeIDMu.Lock()
	defer q.extensionRuntimeIDMu.Unlock()
	if q.extensionRuntimeIDChecked {
		return q.extensionRuntimeIDAvailable, nil
	}

	var columnCount int64
	if err := q.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM pragma_table_info('extensions') WHERE name = 'runtime_id'",
	).Scan(&columnCount); err != nil {
		return false, fmt.Errorf("inspect extensions runtime_id column: %w", err)
	}
	if columnCount == 0 {
		q.extensionRuntimeIDAvailable = false
		q.extensionRuntimeIDChecked = true
		return false, nil
	}

	rows, err := q.db.QueryContext(ctx,
		"SELECT name, partial FROM pragma_index_list('extensions') WHERE \"unique\" = 1")
	if err != nil {
		return false, fmt.Errorf("inspect runtime_id unique indexes: %w", err)
	}
	var indexes []extensionIdentityIndex
	for rows.Next() {
		var index extensionIdentityIndex
		var partial int64
		if err := rows.Scan(&index.name, &partial); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("read runtime_id index metadata: %w", err)
		}
		index.partial = partial != 0
		indexes = append(indexes, index)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, fmt.Errorf("iterate runtime_id index metadata: %w", err)
	}
	if err := rows.Close(); err != nil {
		return false, fmt.Errorf("close runtime_id index metadata: %w", err)
	}

	for _, index := range indexes {
		if index.partial {
			continue
		}
		columnRows, err := q.db.QueryContext(ctx,
			"SELECT name FROM pragma_index_info(?) ORDER BY seqno", index.name)
		if err != nil {
			return false, fmt.Errorf("inspect runtime_id index %q: %w", index.name, err)
		}
		var columns []string
		for columnRows.Next() {
			var name string
			if err := columnRows.Scan(&name); err != nil {
				_ = columnRows.Close()
				return false, fmt.Errorf("read runtime_id index %q: %w", index.name, err)
			}
			columns = append(columns, name)
		}
		if err := columnRows.Err(); err != nil {
			_ = columnRows.Close()
			return false, fmt.Errorf("iterate runtime_id index %q: %w", index.name, err)
		}
		if err := columnRows.Close(); err != nil {
			return false, fmt.Errorf("close runtime_id index %q: %w", index.name, err)
		}
		if len(columns) == 1 && columns[0] == "runtime_id" {
			q.extensionRuntimeIDAvailable = true
			q.extensionRuntimeIDChecked = true
			return true, nil
		}
	}
	return false, fmt.Errorf("%w: runtime_id column exists without a complete unique index", ErrExtensionIdentitySchemaUnsupported)
}

// GetExtensionByRuntimeID resolves the stable sandbox identity. UUIDs use the
// persisted runtime_id unique index; ext-<rowID> remains a compatibility alias
// for legacy databases and in-flight clients. A @<sourceID> suffix is accepted
// without changing the owning extension row.
func (q *Queries) GetExtensionByRuntimeID(ctx context.Context, value string) (Extension, error) {
	base := value
	if at := strings.LastIndex(value, "@"); at >= 0 {
		if at == 0 || at == len(value)-1 || strings.Contains(value[:at], "@") {
			return Extension{}, ErrExtensionRuntimeIDInvalid
		}
		sourceID, err := strconv.ParseInt(value[at+1:], 10, 64)
		if err != nil || sourceID <= 0 {
			return Extension{}, ErrExtensionRuntimeIDInvalid
		}
		base = value[:at]
	}

	if runtimeid.IsValid(base) {
		base = strings.ToLower(base)
		hasRuntimeID, err := q.extensionRuntimeIDColumnAvailable(ctx)
		if err != nil {
			return Extension{}, err
		}
		if !hasRuntimeID {
			return Extension{}, sql.ErrNoRows
		}
		row := q.db.QueryRowContext(ctx,
			"SELECT "+extensionReturningColumns+" FROM extensions WHERE runtime_id = ?", base)
		extension, err := scanExtensionIdentityRow(row)
		if err != nil {
			return Extension{}, err
		}
		extension.RuntimeID = base
		return extension, nil
	}

	if strings.HasPrefix(base, "ext-") {
		idText := strings.TrimPrefix(base, "ext-")
		id, err := strconv.ParseInt(idText, 10, 64)
		if err != nil || id <= 0 || base != fmt.Sprintf("ext-%d", id) {
			return Extension{}, ErrExtensionRuntimeIDInvalid
		}
		return q.GetExtension(ctx, id)
	}
	return Extension{}, ErrExtensionRuntimeIDInvalid
}

func (q *Queries) scanAndHydrateExtensionRow(ctx context.Context, row extensionIdentityRowScanner) (Extension, error) {
	extension, err := scanExtensionIdentityRow(row)
	if err != nil { return Extension{}, err }
	return q.hydrateExtensionRuntimeID(ctx, extension)
}

func (q *Queries) hydrateExtensionRuntimeID(ctx context.Context, extension Extension) (Extension, error) {
	if extension.ID <= 0 { return extension, nil }
	items, err := q.hydrateExtensionRuntimeIDs(ctx, []Extension{extension})
	if err != nil { return Extension{}, err }
	return items[0], nil
}

// hydrateExtensionRuntimeIDs uses one indexed query per bounded batch, not one
// query per extension. Legacy databases without runtime_id require no extra reads.
func (q *Queries) hydrateExtensionRuntimeIDs(ctx context.Context, extensions []Extension) ([]Extension, error) {
	if len(extensions) == 0 { return extensions, nil }
	hasRuntimeID, err := q.extensionRuntimeIDColumnAvailable(ctx)
	if err != nil { return nil, err }
	if !hasRuntimeID { return extensions, nil }

	const batchSize = 400
	runtimeIDs := make(map[int64]string, len(extensions))
	for start := 0; start < len(extensions); start += batchSize {
		end := start + batchSize
		if end > len(extensions) { end = len(extensions) }
		placeholders := strings.TrimRight(strings.Repeat("?,", end-start), ",")
		args := make([]any, 0, end-start)
		for _, extension := range extensions[start:end] { args = append(args, extension.ID) }
		rows, err := q.db.QueryContext(ctx, "SELECT id, runtime_id FROM extensions WHERE id IN ("+placeholders+")", args...)
		if err != nil { return nil, fmt.Errorf("load local extension runtime IDs: %w", err) }
		for rows.Next() {
			var id int64
			var runtimeID string
			if err := rows.Scan(&id, &runtimeID); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan local extension runtime ID: %w", err)
			}
			runtimeIDs[id] = runtimeID
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate local extension runtime IDs: %w", err)
		}
		if err := rows.Close(); err != nil { return nil, fmt.Errorf("close local extension runtime IDs: %w", err) }
	}
	for index := range extensions {
		runtimeID, ok := runtimeIDs[extensions[index].ID]
		if !ok { return nil, fmt.Errorf("extension row %d has no local runtime ID", extensions[index].ID) }
		if !runtimeid.IsValid(runtimeID) { return nil, fmt.Errorf("extension row %d has invalid local runtime ID %q", extensions[index].ID, runtimeID) }
		extensions[index].RuntimeID = runtimeID
	}
	return extensions, nil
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
		return q.scanAndHydrateExtensionRow(ctx, row)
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
	return q.scanAndHydrateExtensionRow(ctx, row)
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
		return q.scanAndHydrateExtensionRow(ctx, row)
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
	return q.scanAndHydrateExtensionRow(ctx, row)
}
