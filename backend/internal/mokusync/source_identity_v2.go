package mokusync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"tsunagu/backend/internal/repository"
)

// sourceIdentityForMediaSourceV2 derives a sync identity only while the source's
// local extension row still points at its owning repository. The current schema
// does not retain repository provenance on media_sources after extension_id is
// cleared, so those rows intentionally remain unresolved until the provenance
// migration exists; package name, Source ID, or display name alone are not enough.
func sourceIdentityForMediaSourceV2(ctx context.Context, q querier, mediaSourceID int64) (SourceIdentityV2, bool, error) {
	var packageName, externalID, indexURL, apkURL string
	var retainedSourceID, extensionSourceID sql.NullInt64
	err := q.QueryRowContext(ctx, `
		SELECT s.package_name, s.external_id, s.legacy_source_id,
		       e.source_id, r.index_url, e.apk_url
		FROM media_sources s
		JOIN extensions e ON e.id = s.extension_id
		JOIN repositories r ON r.id = e.repository_id
		WHERE s.id = ?
		  AND s.kind = 'extension'
		  AND s.extension_id IS NOT NULL
		  AND s.package_name != ''
		  AND s.package_name = e.package_name
	`, mediaSourceID).Scan(
		&packageName, &externalID, &retainedSourceID,
		&extensionSourceID, &indexURL, &apkURL,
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

	var repositoryKey string
	switch {
	case indexURL == "local:sideload" && apkURL == "":
		// An actual sideload has no repository APK URL. An extension moved from
		// a removed repository keeps its old apk_url and must not be reclassified.
		repositoryKey = repository.SideloadRepositoryKey
	case indexURL == "local:sideload" || indexURL == repository.SideloadRepositoryKey:
		// The row was moved into the shared sideload namespace after losing its
		// original repository. Its previous origin cannot be recovered safely.
		return SourceIdentityV2{}, false, nil
	default:
		var err error
		repositoryKey, err = repository.RepositoryIdentityKey(indexURL)
		if err != nil {
			return SourceIdentityV2{}, false, fmt.Errorf("derive repository identity for media source %d: %w", mediaSourceID, err)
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
