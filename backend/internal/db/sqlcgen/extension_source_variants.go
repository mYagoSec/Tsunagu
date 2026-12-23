package sqlcgen

import (
	"context"
	"database/sql"
	"errors"
)

var (
	ErrExtensionSourceVariantOwnerMismatch = errors.New("source variant package does not match its extension owner")
	ErrExtensionSourceVariantProvenanceMismatch = errors.New("source variant belongs to a different repository identity")
)

func (q *Queries) DeleteExtensionSourceVariants(ctx context.Context, packageName string) error {
	_, err := q.db.ExecContext(ctx, `
		DELETE FROM extension_source_variants
		WHERE package_name = ?
		  AND (extension_id IS NULL OR extension_id = (
			SELECT candidate.id FROM extensions candidate WHERE candidate.package_name = extension_source_variants.package_name
		  ))
		  AND (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = extension_source_variants.package_name) = 1
	`, packageName)
	return err
}

func (q *Queries) MarkExtensionSourceVariantsUnavailable(ctx context.Context, packageName string) error {
	_, err := q.db.ExecContext(ctx, `
		UPDATE extension_source_variants
		SET available = FALSE, is_preferred = FALSE, updated_at = CURRENT_TIMESTAMP
		WHERE package_name = ?
		  AND (extension_id IS NULL OR extension_id = (
			SELECT candidate.id FROM extensions candidate WHERE candidate.package_name = extension_source_variants.package_name
		  ))
		  AND (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = extension_source_variants.package_name) = 1
	`, packageName)
	return err
}

func (q *Queries) MarkExtensionSourceVariantsUnavailableByExtensionID(ctx context.Context, extensionID int64) error {
	_, err := q.db.ExecContext(ctx, `
		UPDATE extension_source_variants
		SET available = FALSE, is_preferred = FALSE, updated_at = CURRENT_TIMESTAMP
		WHERE extension_id = ?
		  AND EXISTS (
			SELECT 1 FROM extensions owner
			WHERE owner.id = extension_source_variants.extension_id
			  AND owner.package_name = extension_source_variants.package_name
		  )
	`, extensionID)
	return err
}

func (q *Queries) UpsertExtensionSourceVariant(ctx context.Context, v ExtensionSourceVariant) error {
	result, err := q.db.ExecContext(ctx, `
		INSERT INTO extension_source_variants
			(package_name, source_id, extension_id, repository_key, name, lang, icon_url, content_type, supports_latest, base_url, is_preferred, available, updated_at)
		SELECT ?, ?, ?, (
			SELECT r.repository_key
			FROM extensions owner
			JOIN repositories r ON r.id = owner.repository_id
			WHERE owner.id = ? AND owner.package_name = ?
			  AND (r.index_url != 'local:sideload' OR owner.apk_url = '')
		), ?, ?, ?, ?, ?, ?, ?, TRUE, CURRENT_TIMESTAMP
		WHERE ? IS NULL OR EXISTS (
			SELECT 1 FROM extensions owner
			WHERE owner.id = ? AND owner.package_name = ?
		)
		ON CONFLICT(package_name, source_id) DO UPDATE SET
			extension_id = excluded.extension_id,
			repository_key = COALESCE(extension_source_variants.repository_key, excluded.repository_key),
			name = excluded.name,
			lang = excluded.lang,
			icon_url = excluded.icon_url,
			content_type = excluded.content_type,
			supports_latest = excluded.supports_latest,
			base_url = excluded.base_url,
			is_preferred = excluded.is_preferred,
			available = TRUE,
			updated_at = CURRENT_TIMESTAMP
		WHERE extension_source_variants.repository_key IS NULL
		   OR excluded.repository_key IS NULL
		   OR extension_source_variants.repository_key = excluded.repository_key
	`, v.PackageName, v.SourceID, v.ExtensionID, v.ExtensionID, v.PackageName,
		v.Name, v.Lang, v.IconUrl, v.ContentType, v.SupportsLatest, v.BaseUrl, v.IsPreferred,
		v.ExtensionID, v.ExtensionID, v.PackageName)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		if v.ExtensionID.Valid {
			var ownerMatches bool
			if err := q.db.QueryRowContext(ctx, `
				SELECT EXISTS(
					SELECT 1 FROM extensions owner
					WHERE owner.id = ? AND owner.package_name = ?
				)
			`, v.ExtensionID, v.PackageName).Scan(&ownerMatches); err != nil {
				return err
			}
			if !ownerMatches {
				return ErrExtensionSourceVariantOwnerMismatch
			}
		}
		return ErrExtensionSourceVariantProvenanceMismatch
	}
	return nil
}

func (q *Queries) ListExtensionSourceVariants(ctx context.Context, extensionID int64) ([]ExtensionSourceVariant, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT v.package_name, v.source_id, v.extension_id, v.name, v.lang, v.icon_url, v.content_type,
		       v.supports_latest, v.base_url, v.is_preferred
		FROM extension_source_variants v
		JOIN extensions owner
		  ON owner.id = v.extension_id
		 AND owner.package_name = v.package_name
		WHERE v.extension_id = ?
		ORDER BY v.is_preferred DESC, v.lang, v.source_id
	`, extensionID)
	if err != nil {
		return nil, err
	}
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

// GetExtensionSourceVariant is a legacy package-name lookup. It must not choose one
// repository's variant once that APK package is present in more than one repository.
func (q *Queries) GetExtensionSourceVariant(ctx context.Context, packageName string, sourceID int64) (ExtensionSourceVariant, error) {
	var v ExtensionSourceVariant
	err := q.db.QueryRowContext(ctx, `
		SELECT package_name, source_id, extension_id, name, lang, icon_url, content_type,
		       supports_latest, base_url, is_preferred
		FROM extension_source_variants
		WHERE package_name = ? AND source_id = ?
		  AND (extension_id IS NULL OR extension_id = (
			SELECT candidate.id FROM extensions candidate WHERE candidate.package_name = extension_source_variants.package_name
		  ))
		  AND (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = extension_source_variants.package_name) = 1
	`, packageName, sourceID).Scan(&v.PackageName, &v.SourceID, &v.ExtensionID, &v.Name, &v.Lang,
		&v.IconUrl, &v.ContentType, &v.SupportsLatest, &v.BaseUrl, &v.IsPreferred)
	return v, err
}

func (q *Queries) GetExtensionSourceVariantByExtensionID(ctx context.Context, extensionID int64, sourceID int64) (ExtensionSourceVariant, error) {
	var v ExtensionSourceVariant
	err := q.db.QueryRowContext(ctx, `
		SELECT v.package_name, v.source_id, v.extension_id, v.name, v.lang, v.icon_url, v.content_type,
		       v.supports_latest, v.base_url, v.is_preferred
		FROM extension_source_variants v
		JOIN extensions owner
		  ON owner.id = v.extension_id
		 AND owner.package_name = v.package_name
		WHERE v.extension_id = ? AND v.source_id = ?
	`, extensionID, sourceID).Scan(&v.PackageName, &v.SourceID, &v.ExtensionID, &v.Name, &v.Lang,
		&v.IconUrl, &v.ContentType, &v.SupportsLatest, &v.BaseUrl, &v.IsPreferred)
	return v, err
}

func nullableString(v string) sql.NullString {
	if v == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: v, Valid: true}
}
