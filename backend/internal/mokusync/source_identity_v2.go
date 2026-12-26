package mokusync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"tsunagu/backend/internal/repository"
)

// sourceIdentityForMediaSourceV2 prefers the repository snapshot retained on the
// title source. That snapshot survives extension uninstall/archive and is more
// authoritative than the extension's current owner if its catalog row later moves.
// Older rows without a snapshot may derive V2 only while an exact extension/package
// link still exists; package name or numeric source ID alone never establishes origin.
func sourceIdentityForMediaSourceV2(ctx context.Context, q querier, mediaSourceID int64) (SourceIdentityV2, bool, error) {
	var packageName, externalID string
	var retainedSourceID, extensionSourceID, linkedExtensionID sql.NullInt64
	var retainedRepositoryKey, indexURL, apkURL sql.NullString
	err := q.QueryRowContext(ctx, `
		SELECT s.package_name, s.external_id, s.legacy_source_id,
		       e.id, e.source_id, s.repository_key, r.index_url, e.apk_url
		FROM media_sources s
		LEFT JOIN extensions e
		  ON e.id = s.extension_id
		 AND e.package_name = s.package_name
		LEFT JOIN repositories r ON r.id = e.repository_id
		WHERE s.id = ?
		  AND s.kind = 'extension'
		  AND s.package_name != ''
	`, mediaSourceID).Scan(
		&packageName, &externalID, &retainedSourceID,
		&linkedExtensionID, &extensionSourceID, &retainedRepositoryKey,
		&indexURL, &apkURL,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return SourceIdentityV2{}, false, nil
	}
	if err != nil {
		return SourceIdentityV2{}, false, fmt.Errorf("read retained repository provenance for media source %d: %w", mediaSourceID, err)
	}

	sourceID := int64(0)
	if retainedSourceID.Valid && retainedSourceID.Int64 > 0 {
		sourceID = retainedSourceID.Int64
	} else if extensionSourceID.Valid && extensionSourceID.Int64 > 0 {
		sourceID = extensionSourceID.Int64
	}
	if sourceID == 0 {
		return SourceIdentityV2{}, false, nil
	}

	repositoryKey := ""
	if retainedRepositoryKey.Valid && retainedRepositoryKey.String != "" {
		// Migration 0042 snapshots this as soon as the owner is provable. Prefer
		// it after extension removal or archive; never infer a different owner.
		repositoryKey = retainedRepositoryKey.String
	} else {
		// A NULL snapshot is not enough to recover the repository after detachment.
		// Legacy rows can use the live owner only when the extension/package join
		// above proves that relationship.
		if !linkedExtensionID.Valid || !indexURL.Valid {
			return SourceIdentityV2{}, false, nil
		}
		switch {
		case indexURL.String == "local:sideload" && apkURL.Valid && apkURL.String == "":
			// An actual sideload has no repository APK URL. A remote extension moved
			// into this namespace keeps its APK URL and cannot be reclassified.
			repositoryKey = repository.SideloadRepositoryKey
		case indexURL.String == "local:sideload" || indexURL.String == repository.SideloadRepositoryKey:
			return SourceIdentityV2{}, false, nil
		default:
			var err error
			repositoryKey, err = repository.RepositoryIdentityKey(indexURL.String)
			if err != nil {
				return SourceIdentityV2{}, false, fmt.Errorf("derive repository identity for media source %d: %w", mediaSourceID, err)
			}
		}
	}

	identity := SourceIdentityV2{
		RepositoryKey: repositoryKey,
		PackageName:   packageName,
		SourceID:      sourceID,
		ExternalID:    externalID,
	}
	if _, err := encodeSourceIdentityV2(identity); err != nil {
		return SourceIdentityV2{}, false, fmt.Errorf("validate repository-aware media source %d: %w", mediaSourceID, err)
	}
	return identity, true, nil
}
