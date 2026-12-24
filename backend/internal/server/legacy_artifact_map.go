package server

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	syncpkg "tsunagu/backend/internal/sync"
)

const legacyArtifactIdentityMapPattern = "legacy-artifact-runtime-ids-*.map"

var legacyArtifactPackageNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$`)

type legacyArtifactExtensionRow struct {
	id           int64
	packageName  string
	packageCount int64
}

func buildLegacyArtifactRuntimeIDs(rows []legacyArtifactExtensionRow) map[string]string {
	mapped := make(map[string]string, len(rows))
	ambiguous := make(map[string]struct{})
	for _, row := range rows {
		if row.id <= 0 || row.packageCount != 1 || !legacyArtifactPackageNamePattern.MatchString(row.packageName) {
			continue
		}
		if _, blocked := ambiguous[row.packageName]; blocked {
			continue
		}
		if _, exists := mapped[row.packageName]; exists {
			delete(mapped, row.packageName)
			ambiguous[row.packageName] = struct{}{}
			continue
		}
		mapped[row.packageName] = syncpkg.RuntimeExtensionID(row.id, 0)
	}
	return mapped
}

func encodeLegacyArtifactRuntimeIDMap(mapping map[string]string) []byte {
	keys := make([]string, 0, len(mapping))
	for packageName := range mapping {
		keys = append(keys, packageName)
	}
	sort.Strings(keys)
	var contents strings.Builder
	for _, packageName := range keys {
		fmt.Fprintf(&contents, "%s\t%s\n", packageName, mapping[packageName])
	}
	return []byte(contents.String())
}

func createLegacyArtifactRuntimeIDMap(ctx context.Context, database *sql.DB, storageDir string) (string, int, error) {
	rows, err := database.QueryContext(ctx, `
		SELECT
			extension.id,
			extension.package_name,
			(
				SELECT COUNT(*)
				FROM extensions AS candidate
				WHERE candidate.package_name = extension.package_name
			) AS package_count
		FROM extensions AS extension
		JOIN repositories AS repo ON repo.id = extension.repository_id
		WHERE repo.index_url = 'local:sideload'
		  AND extension.installed = TRUE
		  AND extension.enabled = TRUE
		  AND (extension.jar_path IS NULL OR extension.jar_path = '')
		ORDER BY extension.package_name, extension.id
	`)
	if err != nil {
		return "", 0, fmt.Errorf("query installed legacy extension rows: %w", err)
	}
	var records []legacyArtifactExtensionRow
	for rows.Next() {
		var row legacyArtifactExtensionRow
		if err := rows.Scan(&row.id, &row.packageName, &row.packageCount); err != nil {
			rows.Close()
			return "", 0, fmt.Errorf("scan installed legacy extension row: %w", err)
		}
		records = append(records, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", 0, fmt.Errorf("iterate installed legacy extension rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return "", 0, fmt.Errorf("close installed legacy extension rows: %w", err)
	}

	mapping := buildLegacyArtifactRuntimeIDs(records)
	if len(mapping) == 0 {
		return "", 0, nil
	}
	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		return "", 0, fmt.Errorf("create sandbox storage directory for legacy artifact map: %w", err)
	}

	file, err := os.CreateTemp(storageDir, legacyArtifactIdentityMapPattern)
	if err != nil {
		return "", 0, fmt.Errorf("create sandbox legacy artifact map: %w", err)
	}
	path := file.Name()
	if _, err := file.Write(encodeLegacyArtifactRuntimeIDMap(mapping)); err != nil {
		file.Close()
		os.Remove(path)
		return "", 0, fmt.Errorf("write sandbox legacy artifact map: %w", err)
	}
	if err := file.Sync(); err != nil {
		file.Close()
		os.Remove(path)
		return "", 0, fmt.Errorf("sync sandbox legacy artifact map: %w", err)
	}
	if err := file.Close(); err != nil {
		os.Remove(path)
		return "", 0, fmt.Errorf("close sandbox legacy artifact map: %w", err)
	}
	return path, len(mapping), nil
}
