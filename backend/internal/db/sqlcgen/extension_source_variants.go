package sqlcgen

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
)

var (
	ErrExtensionSourceVariantOwnerMismatch      = errors.New("source variant package does not match its extension owner")
	ErrExtensionSourceVariantProvenanceMismatch = errors.New("source variant belongs to a different repository identity")
)

type extensionSourceVariantIdentityMode int

const (
	extensionSourceVariantLegacyIdentity extensionSourceVariantIdentityMode = iota
	extensionSourceVariantRepositoryIdentity
)

type extensionSourceVariantIdentityCache struct {
	mu             sync.Mutex
	checked        bool
	mode           extensionSourceVariantIdentityMode
	partialUnknown bool
}

// extensionSourceVariantIdentityMode caches only successful schema inspection.
// The cache is shared with WithTx query sets because the database schema does
// not change during normal operation. Failed/cancelled inspections remain retryable.
func (q *Queries) extensionSourceVariantIdentityMode(ctx context.Context) (extensionSourceVariantIdentityMode, bool, error) {
	cache := q.sourceVariantIdentityCache
	if cache == nil {
		return q.inspectExtensionSourceVariantIdentityMode(ctx)
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.checked {
		return cache.mode, cache.partialUnknown, nil
	}
	mode, partialUnknown, err := q.inspectExtensionSourceVariantIdentityMode(ctx)
	if err != nil {
		return extensionSourceVariantLegacyIdentity, false, err
	}
	cache.mode = mode
	cache.partialUnknown = partialUnknown
	cache.checked = true
	return mode, partialUnknown, nil
}

func (q *Queries) inspectExtensionSourceVariantIdentityMode(ctx context.Context) (extensionSourceVariantIdentityMode, bool, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT name, partial FROM pragma_index_list('extension_source_variants')
		WHERE "unique" = 1
	`)
	if err != nil {
		return extensionSourceVariantLegacyIdentity, false, fmt.Errorf("inspect source variant identity indexes: %w", err)
	}
	type indexInfo struct { name string; partial bool }
	var indexes []indexInfo
	for rows.Next() {
		var idx indexInfo
		var partial int64
		if err := rows.Scan(&idx.name, &partial); err != nil {
			rows.Close()
			return extensionSourceVariantLegacyIdentity, false, fmt.Errorf("read source variant identity index: %w", err)
		}
		idx.partial = partial != 0
		indexes = append(indexes, idx)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return extensionSourceVariantLegacyIdentity, false, fmt.Errorf("iterate source variant identity indexes: %w", err)
	}
	if err := rows.Close(); err != nil {
		return extensionSourceVariantLegacyIdentity, false, fmt.Errorf("close source variant identity indexes: %w", err)
	}

	legacy, composite, partialUnknown := false, false, false
	for _, idx := range indexes {
		columnRows, err := q.db.QueryContext(ctx, "SELECT name FROM pragma_index_info(?) ORDER BY seqno", idx.name)
		if err != nil {
			return extensionSourceVariantLegacyIdentity, false, fmt.Errorf("inspect source variant index %q: %w", idx.name, err)
		}
		var columns []string
		for columnRows.Next() {
			var name string
			if err := columnRows.Scan(&name); err != nil {
				columnRows.Close()
				return extensionSourceVariantLegacyIdentity, false, fmt.Errorf("read source variant index %q: %w", idx.name, err)
			}
			columns = append(columns, name)
		}
		if err := columnRows.Err(); err != nil {
			columnRows.Close()
			return extensionSourceVariantLegacyIdentity, false, fmt.Errorf("iterate source variant index %q: %w", idx.name, err)
		}
		if err := columnRows.Close(); err != nil {
			return extensionSourceVariantLegacyIdentity, false, fmt.Errorf("close source variant index %q: %w", idx.name, err)
		}
		key := strings.Join(columns, "\x1f")
		switch {
		case key == "repository_key\x1fpackage_name\x1fsource_id" && !idx.partial:
			composite = true
		case key == "package_name\x1fsource_id" && idx.partial:
			partialUnknown = true
		case key == "package_name\x1fsource_id" && !idx.partial:
			legacy = true
		}
	}
	if legacy {
		return extensionSourceVariantLegacyIdentity, partialUnknown, nil
	}
	if composite {
		return extensionSourceVariantRepositoryIdentity, partialUnknown, nil
	}
	return extensionSourceVariantLegacyIdentity, false, errors.New("unsupported extension_source_variants identity schema")
}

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

// UpsertExtensionSourceVariant derives provenance from the exact local extension row.
// The conflict target follows the schema's actual identity key: global package/source
// in existing databases, or repository/package/source in the future composite schema.
func (q *Queries) UpsertExtensionSourceVariant(ctx context.Context, v ExtensionSourceVariant) error {
	if v.PackageName == "" || v.SourceID <= 0 {
		return errors.New("source variant requires a package name and positive source ID")
	}
	repositoryKey := sql.NullString{}
	if v.ExtensionID.Valid {
		err := q.db.QueryRowContext(ctx, `
			SELECT CASE
				WHEN r.index_url = 'local:sideload' AND owner.apk_url != '' THEN NULL
				ELSE r.repository_key
			END
			FROM extensions owner
			JOIN repositories r ON r.id = owner.repository_id
			WHERE owner.id = ? AND owner.package_name = ?
		`, v.ExtensionID.Int64, v.PackageName).Scan(&repositoryKey)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrExtensionSourceVariantOwnerMismatch
		}
		if err != nil {
			return fmt.Errorf("resolve source variant owner: %w", err)
		}
		// Preserve a previously known origin if this same local row was moved.
		var retained sql.NullString
		err = q.db.QueryRowContext(ctx, `
			SELECT DISTINCT repository_key FROM extension_source_variants
			WHERE extension_id = ? AND package_name = ? AND source_id = ?
			  AND repository_key IS NOT NULL LIMIT 1
		`, v.ExtensionID.Int64, v.PackageName, v.SourceID).Scan(&retained)
		if err == nil {
			repositoryKey = retained
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read retained source variant provenance: %w", err)
		}
	}

	mode, partialUnknown, err := q.extensionSourceVariantIdentityMode(ctx)
	if err != nil {
		return err
	}
	conflictTarget := "ON CONFLICT(package_name, source_id) DO UPDATE"
	if mode == extensionSourceVariantRepositoryIdentity {
		if repositoryKey.Valid {
			// Claim a NULL-provenance row only when its local owner is exact or the
			// package has one possible owner. Never rewrite a known foreign origin.
			if v.ExtensionID.Valid {
				_, err := q.db.ExecContext(ctx, `
					UPDATE extension_source_variants
					SET repository_key = ?
					WHERE package_name = ? AND source_id = ? AND repository_key IS NULL
					  AND (extension_id = ? OR (
						extension_id IS NULL
						AND (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = ?) = 1
					  ))
					  AND NOT EXISTS (
						SELECT 1 FROM extension_source_variants known
						WHERE known.repository_key = ? AND known.package_name = ? AND known.source_id = ?
					  )
				`, repositoryKey, v.PackageName, v.SourceID, v.ExtensionID.Int64, v.PackageName,
					repositoryKey, v.PackageName, v.SourceID)
				if err != nil {
					return fmt.Errorf("claim uniquely recoverable source variant provenance: %w", err)
				}
			}
			conflictTarget = "ON CONFLICT(repository_key, package_name, source_id) DO UPDATE"
		} else {
			if !partialUnknown {
				return ErrExtensionSourceVariantProvenanceMismatch
			}
			conflictTarget = "ON CONFLICT(package_name, source_id) WHERE repository_key IS NULL DO UPDATE"
		}
	}

	query := `
		INSERT INTO extension_source_variants
			(package_name, source_id, extension_id, repository_key, name, lang, icon_url,
			 content_type, supports_latest, base_url, is_preferred, available, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, TRUE, CURRENT_TIMESTAMP)
	` + conflictTarget + `
		SET extension_id = COALESCE(excluded.extension_id, extension_source_variants.extension_id),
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
		WHERE (
			extension_source_variants.extension_id = excluded.extension_id
			OR (
				extension_source_variants.extension_id IS NULL
				AND (
					excluded.extension_id IS NULL
					OR (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = excluded.package_name) = 1
				)
			)
		)
		  AND (
			extension_source_variants.repository_key IS NULL
			OR extension_source_variants.repository_key = excluded.repository_key
		  )
	`
	result, err := q.db.ExecContext(ctx, query,
		v.PackageName, v.SourceID, v.ExtensionID, repositoryKey,
		v.Name, v.Lang, v.IconUrl, v.ContentType, v.SupportsLatest, v.BaseUrl, v.IsPreferred,
	)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrExtensionSourceVariantProvenanceMismatch
	}
	return nil
}

func (q *Queries) ListExtensionSourceVariants(ctx context.Context, extensionID int64) ([]ExtensionSourceVariant, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT v.package_name, v.source_id, v.extension_id, v.repository_key, v.name, v.lang, v.icon_url, v.content_type,
		       v.supports_latest, v.base_url, v.is_preferred, v.available
		FROM extension_source_variants v
		JOIN extensions owner
		  ON owner.id = v.extension_id
		 AND owner.package_name = v.package_name
		JOIN repositories owner_repo ON owner_repo.id = owner.repository_id
		WHERE v.extension_id = ?
		  AND (
			v.repository_key IS NULL
			OR v.repository_key = owner_repo.repository_key
			OR (owner_repo.index_url = 'local:sideload' AND owner.apk_url != '')
		  )
		ORDER BY v.is_preferred DESC, v.lang, v.source_id
	`, extensionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ExtensionSourceVariant, 0)
	for rows.Next() {
		var v ExtensionSourceVariant
		if err := rows.Scan(&v.PackageName, &v.SourceID, &v.ExtensionID, &v.RepositoryKey, &v.Name, &v.Lang, &v.IconUrl,
			&v.ContentType, &v.SupportsLatest, &v.BaseUrl, &v.IsPreferred, &v.Available); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (q *Queries) GetExtensionSourceVariant(ctx context.Context, packageName string, sourceID int64) (ExtensionSourceVariant, error) {
	var v ExtensionSourceVariant
	err := q.db.QueryRowContext(ctx, `
		SELECT v.package_name, v.source_id, v.extension_id, v.repository_key, v.name, v.lang, v.icon_url, v.content_type,
		       v.supports_latest, v.base_url, v.is_preferred, v.available
		FROM extension_source_variants v
		JOIN extensions owner
		  ON owner.package_name = v.package_name
		 AND (v.extension_id IS NULL OR owner.id = v.extension_id)
		JOIN repositories owner_repo ON owner_repo.id = owner.repository_id
		WHERE v.package_name = ? AND v.source_id = ?
		  AND (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = v.package_name) = 1
		  AND (
			v.repository_key IS NULL
			OR v.repository_key = owner_repo.repository_key
			OR (owner_repo.index_url = 'local:sideload' AND owner.apk_url != '')
		  )
	`, packageName, sourceID).Scan(&v.PackageName, &v.SourceID, &v.ExtensionID, &v.RepositoryKey, &v.Name, &v.Lang,
		&v.IconUrl, &v.ContentType, &v.SupportsLatest, &v.BaseUrl, &v.IsPreferred, &v.Available)
	return v, err
}

func (q *Queries) GetExtensionSourceVariantByExtensionID(ctx context.Context, extensionID int64, sourceID int64) (ExtensionSourceVariant, error) {
	var v ExtensionSourceVariant
	err := q.db.QueryRowContext(ctx, `
		SELECT v.package_name, v.source_id, v.extension_id, v.repository_key, v.name, v.lang, v.icon_url, v.content_type,
		       v.supports_latest, v.base_url, v.is_preferred, v.available
		FROM extension_source_variants v
		JOIN extensions owner
		  ON owner.id = v.extension_id
		 AND owner.package_name = v.package_name
		JOIN repositories owner_repo ON owner_repo.id = owner.repository_id
		WHERE v.extension_id = ? AND v.source_id = ?
		  AND (
			v.repository_key IS NULL
			OR v.repository_key = owner_repo.repository_key
			OR (owner_repo.index_url = 'local:sideload' AND owner.apk_url != '')
		  )
	`, extensionID, sourceID).Scan(&v.PackageName, &v.SourceID, &v.ExtensionID, &v.RepositoryKey, &v.Name, &v.Lang,
		&v.IconUrl, &v.ContentType, &v.SupportsLatest, &v.BaseUrl, &v.IsPreferred, &v.Available)
	return v, err
}
