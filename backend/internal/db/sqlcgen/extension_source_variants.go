package sqlcgen

import (
    "context"
    "database/sql"
)

func (q *Queries) DeleteExtensionSourceVariants(ctx context.Context, packageName string) error {
    _, err := q.db.ExecContext(ctx, `DELETE FROM extension_source_variants WHERE package_name = ?`, packageName)
    return err
}

func (q *Queries) UpsertExtensionSourceVariant(ctx context.Context, v ExtensionSourceVariant) error {
    _, err := q.db.ExecContext(ctx, `
        INSERT INTO extension_source_variants
            (package_name, source_id, extension_id, name, lang, icon_url, content_type, supports_latest, base_url, is_preferred, updated_at)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
        ON CONFLICT(package_name, source_id) DO UPDATE SET
            extension_id = excluded.extension_id,
            name = excluded.name,
            lang = excluded.lang,
            icon_url = excluded.icon_url,
            content_type = excluded.content_type,
            supports_latest = excluded.supports_latest,
            base_url = excluded.base_url,
            is_preferred = excluded.is_preferred,
            updated_at = CURRENT_TIMESTAMP
    `, v.PackageName, v.SourceID, v.ExtensionID, v.Name, v.Lang, v.IconUrl, v.ContentType, v.SupportsLatest, v.BaseUrl, v.IsPreferred)
    return err
}

func (q *Queries) ListExtensionSourceVariants(ctx context.Context, extensionID int64) ([]ExtensionSourceVariant, error) {
    rows, err := q.db.QueryContext(ctx, `
        SELECT v.package_name, v.source_id, v.extension_id, v.name, v.lang, v.icon_url, v.content_type,
               v.supports_latest, v.base_url, v.is_preferred
        FROM extension_source_variants v
        WHERE v.extension_id = ?
        ORDER BY v.is_preferred DESC, v.lang, v.source_id
    `, extensionID)
    if err != nil { return nil, err }
    defer rows.Close()
    out := make([]ExtensionSourceVariant, 0)
    for rows.Next() {
        var v ExtensionSourceVariant
        if err := rows.Scan(&v.PackageName, &v.SourceID, &v.ExtensionID, &v.Name, &v.Lang, &v.IconUrl,
            &v.ContentType, &v.SupportsLatest, &v.BaseUrl, &v.IsPreferred); err != nil {
            return nil, err
        }
        out = append(out, v)
    }
    return out, rows.Err()
}

func (q *Queries) GetExtensionSourceVariant(ctx context.Context, packageName string, sourceID int64) (ExtensionSourceVariant, error) {
    var v ExtensionSourceVariant
    err := q.db.QueryRowContext(ctx, `
        SELECT package_name, source_id, extension_id, name, lang, icon_url, content_type,
               supports_latest, base_url, is_preferred
        FROM extension_source_variants
        WHERE package_name = ? AND source_id = ?
    `, packageName, sourceID).Scan(&v.PackageName, &v.SourceID, &v.ExtensionID, &v.Name, &v.Lang,
        &v.IconUrl, &v.ContentType, &v.SupportsLatest, &v.BaseUrl, &v.IsPreferred)
    return v, err
}

// Backup import needs every language-specific source ID, not just extensions.source_id.
func (q *Queries) ListExtensionsWithSourceIDForBackup(ctx context.Context) ([]Extension, error) {
    rows, err := q.db.QueryContext(ctx, `
        SELECT e.id, e.repository_id, e.package_name, e.name, e.version, e.content_type, v.lang,
               e.icon_url, e.icon_local_path, e.apk_url, e.jar_url, e.jar_path, e.installed, e.enabled,
               e.discovered_at, e.installed_at, e.installed_version, e.needs_update, e.is_nsfw,
               v.supports_latest, v.source_id, v.base_url
        FROM extensions e
        JOIN extension_source_variants v ON v.extension_id = e.id
        WHERE e.installed = TRUE AND v.source_id != 0
        UNION ALL
        SELECT e.id, e.repository_id, e.package_name, e.name, e.version, e.content_type, e.lang,
               e.icon_url, e.icon_local_path, e.apk_url, e.jar_url, e.jar_path, e.installed, e.enabled,
               e.discovered_at, e.installed_at, e.installed_version, e.needs_update, e.is_nsfw,
               e.supports_latest, e.source_id, e.base_url
        FROM extensions e
        WHERE e.installed = TRUE AND e.source_id != 0
          AND NOT EXISTS (SELECT 1 FROM extension_source_variants v WHERE v.extension_id = e.id)
        ORDER BY name, lang
    `)
    if err != nil { return nil, err }
    defer rows.Close()
    out := make([]Extension, 0)
    for rows.Next() {
        var e Extension
        if err := rows.Scan(&e.ID, &e.RepositoryID, &e.PackageName, &e.Name, &e.Version, &e.ContentType,
            &e.Lang, &e.IconUrl, &e.IconLocalPath, &e.ApkUrl, &e.JarUrl, &e.JarPath, &e.Installed,
            &e.Enabled, &e.DiscoveredAt, &e.InstalledAt, &e.InstalledVersion, &e.NeedsUpdate,
            &e.IsNsfw, &e.SupportsLatest, &e.SourceID, &e.BaseUrl); err != nil {
            return nil, err
        }
        out = append(out, e)
    }
    return out, rows.Err()
}

func nullableString(v string) sql.NullString {
    if v == "" { return sql.NullString{} }
    return sql.NullString{String: v, Valid: true}
}
