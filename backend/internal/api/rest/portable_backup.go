package rest

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tsunagu/backend/internal/backup"
	"tsunagu/backend/internal/config"
	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/backup/mihonpb"
	"tsunagu/backend/internal/repository"
	"tsunagu/backend/internal/sandbox"
	sandboxv1 "tsunagu/backend/internal/sandbox/gen/sandbox/v1"
	syncpkg "tsunagu/backend/internal/sync"
)

const (
	maxPortableSettingsBytes = 8 << 20
	maxPortableExtensionBytes = 64 << 20
)

type BackupExportHandler struct {
	Q *sqlcgen.Queries
	DB *sql.DB
	Cfg *config.Store
	ExtensionsDir string
	JarCacheDir string
	CoverCacheDir string
}

func (h *BackupExportHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPortableSettingsBytes+1<<20)
	var request struct {
		Settings json.RawMessage `json:"settings"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || len(request.Settings) == 0 || !json.Valid(request.Settings) {
		http.Error(w, "a valid Moku settings object is required", http.StatusBadRequest)
		return
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(request.Settings, &settings); err != nil || settings == nil {
		http.Error(w, "settings must be a JSON object", http.StatusBadRequest)
		return
	}
	if len(request.Settings) > maxPortableSettingsBytes {
		http.Error(w, "settings payload exceeds the size limit", http.StatusRequestEntityTooLarge)
		return
	}
	if h.Q == nil || h.DB == nil || h.Cfg == nil {
		http.Error(w, "backup service is not configured", http.StatusInternalServerError)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	library, err := backup.Export(ctx, h.Q)
	if err != nil {
		http.Error(w, fmt.Sprintf("could not export library: %v", err), http.StatusInternalServerError)
		return
	}
	libraryBytes, err := backup.WriteMihonBytes(library)
	if err != nil {
		http.Error(w, fmt.Sprintf("could not encode library: %v", err), http.StatusInternalServerError)
		return
	}

	repositories, err := exportPortableRepositories(ctx, h.DB)
	if err != nil {
		http.Error(w, fmt.Sprintf("could not export extension repositories: %v", err), http.StatusInternalServerError)
		return
	}
	extensions, err := exportPortableExtensions(ctx, h.DB, h.ExtensionsDir, h.JarCacheDir)
	if err != nil {
		http.Error(w, fmt.Sprintf("could not export installed extensions: %v", err), http.StatusInternalServerError)
		return
	}
	sourceVariants, err := exportPortableSourceVariants(ctx, h.DB)
	if err != nil {
		http.Error(w, fmt.Sprintf("could not export source variants: %v", err), http.StatusInternalServerError)
		return
	}
	sourceProvenance, err := exportPortableSourceProvenance(ctx, h.DB, library)
	if err != nil {
		http.Error(w, fmt.Sprintf("could not export library source provenance: %v", err), http.StatusInternalServerError)
		return
	}
	covers, err := exportPortableCovers(ctx, h.DB, library, h.CoverCacheDir)
	if err != nil {
		http.Error(w, fmt.Sprintf("could not export local covers: %v", err), http.StatusInternalServerError)
		return
	}

	raw, err := backup.WriteMokuArchiveV3(libraryBytes, covers, repositories, extensions, sourceVariants, sourceProvenance, request.Settings)
	if err != nil {
		http.Error(w, fmt.Sprintf("could not build portable Moku backup: %v", err), http.StatusInternalServerError)
		return
	}
	filename := "moku-full-backup-" + time.Now().Format("20060102-150405") + ".mokubackup"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+filename+"\"")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(raw)))
	w.Header().Set("X-Moku-Backup-Version", "3")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func portableRepositoryKey(indexURL, storedKey string) (string, error) {
	if indexURL == "local:sideload" {
		if storedKey != "" && storedKey != repository.SideloadRepositoryKey {
			return "", fmt.Errorf("sideload repository has conflicting identity %q", storedKey)
		}
		return repository.SideloadRepositoryKey, nil
	}
	key, err := repository.RepositoryIdentityKey(indexURL)
	if err != nil {
		return "", err
	}
	if storedKey != "" && storedKey != key {
		return "", fmt.Errorf("repository URL %q does not match its stored identity", indexURL)
	}
	return key, nil
}

func exportPortableRepositories(ctx context.Context, db *sql.DB) ([]backup.MokuArchiveRepositoryInfo, error) {
	rows, err := db.QueryContext(ctx, `
SELECT index_url, COALESCE(name, ''), content_type, COALESCE(repository_key, '')
FROM repositories
WHERE index_url NOT LIKE 'local:%'
ORDER BY added_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]backup.MokuArchiveRepositoryInfo, 0)
	for rows.Next() {
		var item backup.MokuArchiveRepositoryInfo
		var storedKey string
		if err := rows.Scan(&item.IndexURL, &item.Name, &item.ContentType, &storedKey); err != nil {
			return nil, err
		}
		item.RepositoryKey, err = portableRepositoryKey(item.IndexURL, storedKey)
		if err != nil {
			return nil, fmt.Errorf("repository %q: %w", item.IndexURL, err)
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func exportPortableExtensions(ctx context.Context, db *sql.DB, extensionDir, jarCacheDir string) ([]backup.MokuArchiveExtension, error) {
	rows, err := db.QueryContext(ctx, `
SELECT e.package_name, e.name, e.version, COALESCE(e.installed_version, ''),
       e.content_type, e.lang, e.source_id, r.index_url, COALESCE(r.repository_key, ''),
       e.enabled, COALESCE(e.jar_path, ''), e.apk_url
FROM extensions e
JOIN repositories r ON r.id = e.repository_id
WHERE e.installed = TRUE
ORDER BY e.package_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]backup.MokuArchiveExtension, 0)
	for rows.Next() {
		var item backup.MokuArchiveExtension
		var jarPath, storedKey, apkURL string
		if err := rows.Scan(
			&item.PackageName, &item.Name, &item.Version, &item.InstalledVersion,
			&item.ContentType, &item.Lang, &item.SourceID, &item.RepositoryIndexURL,
			&storedKey, &item.Enabled, &jarPath, &apkURL,
		); err != nil {
			return nil, err
		}
		// A remote extension moved to Sideloaded retains an APK URL. Its old
		// repository cannot be recovered from the extension row, so don't invent
		// Sideload as its historical owner.
		if item.RepositoryIndexURL == "local:sideload" && apkURL != "" {
			item.RepositoryIndexURL = ""
			item.RepositoryKey = ""
		} else {
			item.RepositoryKey, err = portableRepositoryKey(item.RepositoryIndexURL, storedKey)
			if err != nil {
				return nil, fmt.Errorf("extension %q repository: %w", item.PackageName, err)
			}
		}
		for _, ext := range []string{"apk", "jar", "js"} {
			candidate := filepath.Join(extensionDir, item.PackageName+"."+ext)
			data, ok, err := readPortableExtension(candidate, extensionDir, jarCacheDir)
			if err != nil {
				return nil, fmt.Errorf("read extension %s: %w", item.PackageName, err)
			}
			if ok {
				item.BinaryType = ext
				item.Bytes = data
				break
			}
		}
		if len(item.Bytes) == 0 && jarPath != "" {
			data, ok, err := readPortableExtension(jarPath, extensionDir, jarCacheDir)
			if err != nil {
				return nil, fmt.Errorf("read cached extension %s: %w", item.PackageName, err)
			}
			if ok {
				ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(jarPath)), ".")
				if ext == "apk" || ext == "jar" || ext == "js" {
					item.BinaryType = ext
					item.Bytes = data
				}
			}
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func exportPortableSourceVariants(ctx context.Context, db *sql.DB) ([]backup.MokuArchiveSourceVariantInfo, error) {
	rows, err := db.QueryContext(ctx, `
SELECT v.package_name, v.source_id,
       COALESCE(v.repository_key,
           CASE WHEN r.repository_key IS NOT NULL
                     AND (r.index_url != 'local:sideload' OR e.apk_url = '')
                THEN r.repository_key END),
       v.name, v.lang, COALESCE(v.icon_url, ''), v.content_type,
       v.supports_latest, v.base_url, v.is_preferred, v.available
FROM extension_source_variants v
LEFT JOIN extensions e
  ON e.id = v.extension_id AND e.package_name = v.package_name
LEFT JOIN repositories r ON r.id = e.repository_id
WHERE v.repository_key IS NOT NULL
   OR (e.id IS NOT NULL AND r.repository_key IS NOT NULL
       AND (r.index_url != 'local:sideload' OR e.apk_url = ''))
ORDER BY v.package_name, v.source_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]backup.MokuArchiveSourceVariantInfo, 0)
	for rows.Next() {
		var item backup.MokuArchiveSourceVariantInfo
		if err := rows.Scan(
			&item.PackageName, &item.SourceID, &item.RepositoryKey,
			&item.Name, &item.Lang, &item.IconURL, &item.ContentType,
			&item.SupportsLatest, &item.BaseURL, &item.IsPreferred, &item.Available,
		); err != nil {
			return nil, err
		}
		if !validPortableRepositoryKey(item.RepositoryKey) {
			continue
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func exportPortableSourceProvenance(ctx context.Context, db *sql.DB, library *mihonpb.Backup) ([]backup.MokuArchiveSourceProvenance, error) {
	identities := make(map[string]int, len(library.Manga))
	for _, manga := range library.Manga {
		if manga != nil && manga.Source > 0 && manga.Url != "" {
			identities[fmt.Sprintf("%d\x1f%s", manga.Source, manga.Url)]++
		}
	}
	rows, err := db.QueryContext(ctx, `
SELECT COALESCE(s.legacy_source_id, e.source_id, 0), m.external_id,
       s.package_name,
       COALESCE(s.repository_key,
           CASE WHEN e.id IS NOT NULL AND r.repository_key IS NOT NULL
                     AND (r.index_url != 'local:sideload' OR e.apk_url = '')
                THEN r.repository_key END, ''),
       COALESCE(NULLIF(s.repository_name, ''),
                NULLIF(snapshot_repo.name, ''), snapshot_repo.index_url,
                NULLIF(r.name, ''), r.index_url, ''),
       COALESCE(NULLIF(s.extension_name, ''), e.name, '')
FROM media_sources s
JOIN media m ON m.id = s.media_id
LEFT JOIN extensions e
  ON e.id = s.extension_id AND e.package_name = s.package_name
LEFT JOIN repositories r ON r.id = e.repository_id
LEFT JOIN repositories snapshot_repo ON snapshot_repo.repository_key = s.repository_key
WHERE s.kind = 'extension'
  AND COALESCE(s.legacy_source_id, e.source_id, 0) > 0
  AND s.package_name != ''
ORDER BY s.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]backup.MokuArchiveSourceProvenance, 0)
	for rows.Next() {
		var item backup.MokuArchiveSourceProvenance
		if err := rows.Scan(
			&item.SourceID, &item.URL, &item.PackageName, &item.RepositoryKey,
			&item.RepositoryName, &item.ExtensionName,
		); err != nil {
			return nil, err
		}
		identity := fmt.Sprintf("%d\x1f%s", item.SourceID, item.URL)
		if identities[identity] != 1 || !validPortableRepositoryKey(item.RepositoryKey) ||
			!validPortablePackageName(item.PackageName) {
			continue
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// A duplicated source identity is ambiguous; omit every copy instead of
	// allowing iteration order to decide which repository wins.
	counts := make(map[string]int, len(result))
	for _, item := range result {
		key := fmt.Sprintf("%d\x1f%s", item.SourceID, item.URL)
		counts[key]++
	}
	filtered := result[:0]
	for _, item := range result {
		key := fmt.Sprintf("%d\x1f%s", item.SourceID, item.URL)
		if counts[key] == 1 {
			filtered = append(filtered, item)
		}
	}
	return filtered, nil
}

func validPortableRepositoryKey(value string) bool {
	if value == repository.SideloadRepositoryKey {
		return true
	}
	const prefix = "repo:v1:"
	if !strings.HasPrefix(value, prefix) || len(value) != len(prefix)+64 {
		return false
	}
	for _, r := range value[len(prefix):] {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F') {
			return false
		}
	}
	return true
}

func validPortablePackageName(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for i, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' ||
			r >= '0' && r <= '9' || (i > 0 && (r == '.' || r == '_' || r == '-'))) {
			return false
		}
	}
	return true
}

func readPortableExtension(candidate, extensionDir, jarCacheDir string) ([]byte, bool, error) {
	if candidate == "" {
		return nil, false, nil
	}
	allowed := false
	for _, base := range []string{extensionDir, jarCacheDir} {
		if base == "" {
			continue
		}
		baseAbs, err := filepath.Abs(base)
		if err != nil {
			continue
		}
		candidateAbs, err := filepath.Abs(candidate)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(baseAbs, candidateAbs)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel) {
			allowed = true
			break
		}
	}
	if !allowed {
		return nil, false, nil
	}
	info, err := os.Stat(candidate)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxPortableExtensionBytes {
		return nil, false, nil
	}
	data, err := os.ReadFile(candidate)
	if err != nil {
		return nil, false, err
	}
	return data, len(data) > 0, nil
}

func exportPortableCovers(ctx context.Context, db *sql.DB, library *mihonpb.Backup, coverCacheDir string) ([]backup.MokuArchiveCover, error) {
	if strings.TrimSpace(coverCacheDir) == "" {
		return nil, fmt.Errorf("cover cache directory is empty")
	}
	identities := make(map[string]int, len(library.Manga))
	for _, manga := range library.Manga {
		if manga != nil && manga.Source > 0 && manga.Url != "" {
			identities[fmt.Sprintf("%d\x1f%s", manga.Source, manga.Url)]++
		}
	}
	rows, err := db.QueryContext(ctx, `
SELECT COALESCE(s.legacy_source_id, e.source_id), m.external_id, m.title, m.cover_local_path
FROM media_sources s
JOIN media m ON m.id = s.media_id
LEFT JOIN extensions e ON e.id = s.extension_id
WHERE s.kind = 'extension'
  AND s.priority = 0
  AND m.added_at IS NOT NULL
  AND COALESCE(s.legacy_source_id, e.source_id, 0) > 0
  AND COALESCE(m.cover_local_path, '') != ''
ORDER BY m.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	covers := make([]backup.MokuArchiveCover, 0)
	seen := make(map[string]struct{})
	for rows.Next() {
		var item backup.MokuArchiveCover
		var localPath string
		if err := rows.Scan(&item.SourceID, &item.URL, &item.Title, &localPath); err != nil {
			return nil, err
		}
		identity := fmt.Sprintf("%d\x1f%s", item.SourceID, item.URL)
		if identities[identity] != 1 {
			continue
		}
		if _, duplicate := seen[identity]; duplicate {
			continue
		}
		seen[identity] = struct{}{}
		ext := strings.ToLower(filepath.Ext(localPath))
		if ext != ".jpg" && ext != ".jpeg" && ext != ".png" && ext != ".gif" && ext != ".webp" {
			continue
		}
		if !isPathWithin(localPath, coverCacheDir) {
			continue
		}
		info, err := os.Lstat(localPath)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 16<<20 {
			continue
		}
		data, err := os.ReadFile(localPath)
		if err != nil {
			return nil, err
		}
		if !validPortableCover(data, ext) {
			continue
		}
		item.Ext = ext
		item.Bytes = data
		covers = append(covers, item)
	}
	return covers, rows.Err()
}

func isPathWithin(candidate, base string) bool {
	baseAbs, err := filepath.Abs(base)
	if err != nil {
		return false
	}
	candidateAbs, err := filepath.Abs(candidate)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(baseAbs, candidateAbs)
	return err == nil && rel != "." && rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)
}

func validPortableCover(data []byte, extension string) bool {
	switch strings.ToLower(extension) {
	case ".jpg", ".jpeg":
		return len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff
	case ".png":
		return len(data) >= 8 && string(data[:8]) == string([]byte{137, 80, 78, 71, 13, 10, 26, 10})
	case ".gif":
		return len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a")
	case ".webp":
		return len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP"
	default:
		return false
	}
}


func ensurePortableRepository(ctx context.Context, db *sql.DB, item backup.MokuArchiveRepositoryInfo) (int64, error) {
	key, err := portableRepositoryKey(item.IndexURL, item.RepositoryKey)
	if err != nil || key == repository.SideloadRepositoryKey {
		if err == nil {
			err = fmt.Errorf("remote repository cannot use the Sideload identity")
		}
		return 0, err
	}
	var id int64
	var existingURL, existingKey string
	err = db.QueryRowContext(ctx, `
SELECT id, index_url, COALESCE(repository_key, '')
FROM repositories
WHERE repository_key = ? OR index_url = ?
ORDER BY CASE WHEN repository_key = ? THEN 0 ELSE 1 END
LIMIT 1`, key, item.IndexURL, key).Scan(&id, &existingURL, &existingKey)
	if err == nil {
		if existingKey != "" && existingKey != key {
			return 0, fmt.Errorf("existing repository row %d has a conflicting identity", id)
		}
		existingURLKey, keyErr := repository.RepositoryIdentityKey(existingURL)
		if keyErr != nil || existingURLKey != key {
			return 0, fmt.Errorf("existing repository row %d does not match archived identity", id)
		}
		_, err = db.ExecContext(ctx, `
UPDATE repositories
SET repository_key = ?, name = CASE WHEN ? != '' THEN ? ELSE name END,
    content_type = ?, archived_at = NULL
WHERE id = ? AND (repository_key IS NULL OR repository_key = ?)`,
			key, item.Name, item.Name, item.ContentType, id, key)
		return id, err
	}
	if err != sql.ErrNoRows {
		return 0, err
	}
	err = db.QueryRowContext(ctx, `
INSERT INTO repositories (index_url, name, content_type, repository_key)
VALUES (?, ?, ?, ?)
RETURNING id`, item.IndexURL, nullablePortableName(item.Name), item.ContentType, key).Scan(&id)
	return id, err
}

func nullablePortableName(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func ensurePortableSideloadRepository(ctx context.Context, db *sql.DB) (int64, error) {
	var id int64
	err := db.QueryRowContext(ctx, "SELECT id FROM repositories WHERE index_url = 'local:sideload'").Scan(&id)
	if err == nil {
		result, updateErr := db.ExecContext(ctx, `
UPDATE repositories SET repository_key = ?
WHERE id = ? AND (repository_key IS NULL OR repository_key = ?)`,
			repository.SideloadRepositoryKey, id, repository.SideloadRepositoryKey)
		if updateErr != nil {
			return 0, updateErr
		}
		affected, updateErr := result.RowsAffected()
		if updateErr != nil || affected != 1 {
			return 0, fmt.Errorf("sideload repository has a conflicting identity")
		}
		return id, nil
	}
	if err != sql.ErrNoRows {
		return 0, err
	}
	err = db.QueryRowContext(ctx, `
INSERT INTO repositories (index_url, name, content_type, repository_key)
VALUES ('local:sideload', 'Sideloaded', 'manga', ?)
RETURNING id`, repository.SideloadRepositoryKey).Scan(&id)
	return id, err
}

type portableRestoreStats struct {
	repositories int
	installed int
	failed int
	warnings []string
}

func restorePortableExtensions(ctx context.Context, db *sql.DB, q *sqlcgen.Queries, sy *syncpkg.Syncer, sc *sandbox.SupervisedClient, extensionsDir string, archive *backup.MokuArchive) portableRestoreStats {
	var stats portableRestoreStats
	if archive == nil {
		return stats
	}
	repositoryIDs := make(map[string]int64, len(archive.Manifest.Repositories))
	repositoryURLs := make(map[string]int64, len(archive.Manifest.Repositories))
	for _, repo := range archive.Manifest.Repositories {
		id, err := ensurePortableRepository(ctx, db, repo)
		if err != nil {
			stats.warnings = append(stats.warnings, fmt.Sprintf("repository %s could not be restored: %v", repo.IndexURL, err))
			continue
		}
		key, _ := portableRepositoryKey(repo.IndexURL, repo.RepositoryKey)
		repositoryIDs[key] = id
		repositoryURLs[repo.IndexURL] = id
		stats.repositories++
		if sy != nil {
			if _, err := sy.SyncRepository(ctx, id); err != nil {
				stats.warnings = append(stats.warnings, fmt.Sprintf("repository %s was added but could not be synced: %v", repo.IndexURL, err))
			}
		}
	}
	if len(archive.Extensions) == 0 {
		return stats
	}
	if sy == nil || sc == nil || strings.TrimSpace(extensionsDir) == "" {
		stats.failed = len(archive.Extensions)
		stats.warnings = append(stats.warnings, "installed extensions were not restored because the extension service is unavailable")
		return stats
	}
	sideloadID, err := ensurePortableSideloadRepository(ctx, db)
	if err != nil {
		stats.warnings = append(stats.warnings, "sideload repository could not be prepared: "+err.Error())
		return stats
	}
	client, clientErr := sc.Ensure(ctx)
	for _, item := range archive.Extensions {
		targetKey := item.RepositoryKey
		if targetKey == "" && item.RepositoryIndexURL != "" {
			targetKey, err = portableRepositoryKey(item.RepositoryIndexURL, "")
			if err != nil {
				stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s has invalid repository identity: %v", item.PackageName, err))
				stats.failed++
				continue
			}
		}
		if targetKey == "" {
			stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s has no verifiable repository origin and was not restored", item.PackageName))
			stats.failed++
			continue
		}
		repositoryID := int64(0)
		if targetKey == repository.SideloadRepositoryKey {
			repositoryID = sideloadID
		} else {
			repositoryID = repositoryIDs[targetKey]
			if repositoryID == 0 && item.RepositoryIndexURL != "" {
				repositoryID = repositoryURLs[item.RepositoryIndexURL]
			}
		}
		if repositoryID == 0 {
			stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s refers to a repository that could not be restored", item.PackageName))
			stats.failed++
			continue
		}

		// The schema still has global UNIQUE(package_name). Never let a backup
		// reassign an existing package from a different repository.
		var existingID int64
		var existingURL, existingKey, existingAPKURL string
		ownerErr := db.QueryRowContext(ctx, `
SELECT e.id, r.index_url, COALESCE(r.repository_key, ''), e.apk_url
FROM extensions e
JOIN repositories r ON r.id = e.repository_id
WHERE e.package_name = ?
LIMIT 1`, item.PackageName).Scan(&existingID, &existingURL, &existingKey, &existingAPKURL)
		existingOwner := ownerErr == nil
		if ownerErr != nil && ownerErr != sql.ErrNoRows {
			stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s ownership could not be checked: %v", item.PackageName, ownerErr))
			stats.failed++
			continue
		}
		if existingOwner {
			currentKey := existingKey
			if currentKey == "" {
				if existingURL == "local:sideload" {
					if existingAPKURL == "" {
						currentKey = repository.SideloadRepositoryKey
					}
				} else {
					currentKey, _ = repository.RepositoryIdentityKey(existingURL)
				}
			}
			if currentKey == "" || currentKey != targetKey {
				stats.warnings = append(stats.warnings, fmt.Sprintf(
					"extension %s was not restored: package already belongs to a different or unknown repository; current ownership was left untouched",
					item.PackageName,
				))
				stats.failed++
				continue
			}
		}

		var repositoryVersion, apkURL string
		var jarURL, baseURL sql.NullString
		if existingOwner {
			_ = db.QueryRowContext(ctx, "SELECT version, apk_url, jar_url, base_url FROM extensions WHERE id = ?", existingID).
				Scan(&repositoryVersion, &apkURL, &jarURL, &baseURL)
		}
		versionToStore := item.Version
		if repositoryVersion != "" && targetKey != repository.SideloadRepositoryKey {
			versionToStore = repositoryVersion
		}
		installedVersionToStore := portableInstalledVersion(item)
		installed := false
		binaryPath := ""

		// Only unload the package after proving the current row belongs to this repository.
		if existingOwner && clientErr == nil {
			if _, unloadErr := client.UnloadExtension(ctx, item.PackageName); unloadErr != nil {
				stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s could not be replaced: %v", item.PackageName, unloadErr))
				stats.failed++
				continue
			}
		}
		switch {
		case len(item.Bytes) > 0 && item.Enabled:
			if clientErr != nil {
				stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s could not be loaded: %v", item.PackageName, clientErr))
				stats.failed++
				continue
			}
			tempPath, err := sy.SideloadTempPath(item.BinaryType)
			if err != nil {
				stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s could not be staged: %v", item.PackageName, err))
				stats.failed++
				continue
			}
			writeErr := os.WriteFile(tempPath, item.Bytes, 0o600)
			if writeErr == nil {
				var result sqlcgen.Extension
				result, writeErr = sy.InstallExtensionFile(ctx, client, tempPath)
				if writeErr == nil && result.PackageName != item.PackageName {
					writeErr = fmt.Errorf("binary package is %s, expected %s", result.PackageName, item.PackageName)
					_, _ = client.UnloadExtension(ctx, result.PackageName)
				}
			}
			_ = os.Remove(tempPath)
			if writeErr != nil {
				stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s could not be installed: %v", item.PackageName, writeErr))
				stats.failed++
				continue
			}
			binaryPath = filepath.Join(extensionsDir, item.PackageName+"."+item.BinaryType)
			installed = true
		case len(item.Bytes) > 0:
			if err := os.MkdirAll(extensionsDir, 0o755); err != nil {
				stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s could not be stored: %v", item.PackageName, err))
				stats.failed++
				continue
			}
			dest := filepath.Join(extensionsDir, item.PackageName+"."+item.BinaryType)
			if err := os.WriteFile(dest, item.Bytes, 0o600); err != nil {
				stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s could not be stored: %v", item.PackageName, err))
				stats.failed++
				continue
			}
			binaryPath = dest
			if targetKey == repository.SideloadRepositoryKey {
				_, err := q.UpsertSideloadedExtension(ctx, sqlcgen.UpsertSideloadedExtensionParams{
					RepositoryID: sideloadID, PackageName: item.PackageName, Name: item.Name,
					Version: item.Version, ContentType: item.ContentType, Lang: item.Lang,
				})
				if err != nil {
					stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s metadata could not be saved: %v", item.PackageName, err))
					stats.failed++
					continue
				}
			}
			installed = true
		case targetKey != repository.SideloadRepositoryKey:
			result, err := sy.InstallExtension(ctx, item.PackageName)
			if err == nil {
				versionToStore = result.Version
				installedVersionToStore = result.Version
			}
			if err == nil && item.Enabled {
				if clientErr != nil {
					err = clientErr
				} else {
					_, err = client.LoadExtensions(ctx, []*sandboxv1.ExtensionToLoad{{
						ExtensionId: result.PackageName, JarPath: result.JarPath.String,
						ContentType: sandbox.ContentTypeToProto(result.ContentType), Lang: result.Lang,
					}})
				}
			}
			if err != nil {
				stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s could not be downloaded from its repository: %v", item.PackageName, err))
				stats.failed++
				continue
			}
			installed = true
		default:
			stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s has no binary in the backup", item.PackageName))
			stats.failed++
			continue
		}
		if installed {
			var restoredID, restoredRepositoryID int64
			if err := db.QueryRowContext(ctx,
				"SELECT id, repository_id FROM extensions WHERE package_name = ?", item.PackageName,
			).Scan(&restoredID, &restoredRepositoryID); err != nil {
				stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s was processed but no metadata row exists: %v", item.PackageName, err))
				stats.failed++
				continue
			}
			// InstallExtensionFile may first register an archive binary as
			// Sideloaded. Reassign it only when it is still that exact row or
			// already belongs to the verified target repository.
			if restoredRepositoryID != repositoryID && restoredRepositoryID != sideloadID {
				stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s metadata belongs to another repository and was left untouched", item.PackageName))
				stats.failed++
				continue
			}
			result, err := db.ExecContext(ctx, `
UPDATE extensions
SET repository_id = ?, name = ?, version = ?, content_type = ?, lang = ?,
    apk_url = ?, jar_url = ?, base_url = ?,
    installed = TRUE, enabled = ?, installed_version = ?, source_id = ?,
    jar_path = CASE WHEN ? != '' THEN ? ELSE jar_path END
WHERE id = ? AND package_name = ? AND repository_id IN (?, ?)`,
				repositoryID, item.Name, versionToStore, item.ContentType, item.Lang,
				apkURL, jarURL, baseURL, item.Enabled, installedVersionToStore,
				item.SourceID, binaryPath, binaryPath, restoredID, item.PackageName,
				repositoryID, sideloadID,
			)
			if err != nil {
				stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s was installed but its original metadata could not be restored: %v", item.PackageName, err))
				stats.failed++
				continue
			}
			affected, err := result.RowsAffected()
			if err != nil || affected != 1 {
				stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s ownership changed during restore; metadata was not reassigned", item.PackageName))
				stats.failed++
				continue
			}
			if targetKey != repository.SideloadRepositoryKey {
				if _, err := db.ExecContext(ctx, `
UPDATE extension_source_variants
SET repository_key = ?, available = available, updated_at = CURRENT_TIMESTAMP
WHERE package_name = ? AND extension_id = ? AND repository_key = ?`,
					targetKey, item.PackageName, restoredID, repository.SideloadRepositoryKey); err != nil {
					stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s installed, but new source variants could not be assigned to its archived repository: %v", item.PackageName, err))
				}
			}
			stats.installed++
		}
	}
	return stats
}

func portableInstalledVersion(item backup.MokuArchiveExtension) string {
	if item.InstalledVersion != "" {
		return item.InstalledVersion
	}
	return item.Version
}

// Keep imports for the backend package types in one place; both upload and
// export use the same content-type enum conversion when loading extensions.


func restorePortableSourceProvenance(ctx context.Context, db *sql.DB, archive *backup.MokuArchive) []string {
	if archive == nil || archive.Manifest.Version < 3 || len(archive.SourceProvenance) == 0 {
		return nil
	}
	var warnings []string
	for _, item := range archive.SourceProvenance {
		rows, err := db.QueryContext(ctx, `
SELECT s.id, s.package_name, COALESCE(s.repository_key, ''),
       s.extension_id
FROM media_sources s
LEFT JOIN extensions e ON e.id = s.extension_id
WHERE s.kind = 'extension'
  AND s.external_id = ?
  AND (
      s.legacy_source_id = ?
      OR (s.legacy_source_id IS NULL AND COALESCE(e.source_id, 0) = ?)
  )
ORDER BY s.id`, item.URL, item.SourceID, item.SourceID)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("source %d %s provenance could not be checked: %v", item.SourceID, item.URL, err))
			continue
		}
		type sourceRow struct {
			id int64
			packageName string
			repositoryKey string
			extensionID sql.NullInt64
		}
		var matches []sourceRow
		for rows.Next() {
			var row sourceRow
			if err := rows.Scan(&row.id, &row.packageName, &row.repositoryKey, &row.extensionID); err != nil {
				err = rows.Close()
				_ = err
				warnings = append(warnings, fmt.Sprintf("source %d %s provenance could not be read", item.SourceID, item.URL))
				matches = nil
				break
			}
			matches = append(matches, row)
		}
		rowErr := rows.Err()
		_ = rows.Close()
		if rowErr != nil {
			warnings = append(warnings, fmt.Sprintf("source %d %s provenance lookup failed: %v", item.SourceID, item.URL, rowErr))
			continue
		}
		if len(matches) != 1 {
			warnings = append(warnings, fmt.Sprintf("source %d %s provenance was not restored because the library match is not unique", item.SourceID, item.URL))
			continue
		}
		row := matches[0]
		if row.packageName != "" && row.packageName != item.PackageName {
			warnings = append(warnings, fmt.Sprintf("source %d %s provenance conflicts with its stored package; left unchanged", item.SourceID, item.URL))
			continue
		}
		if row.repositoryKey != "" && row.repositoryKey != item.RepositoryKey {
			warnings = append(warnings, fmt.Sprintf("source %d %s provenance conflicts with its stored repository; left unchanged", item.SourceID, item.URL))
			continue
		}
		detachExtension := false
		if row.extensionID.Valid {
			var ownerPackage, ownerKey, ownerURL, ownerAPK string
			err := db.QueryRowContext(ctx, `
SELECT e.package_name, COALESCE(r.repository_key, ''), r.index_url, e.apk_url
FROM extensions e
JOIN repositories r ON r.id = e.repository_id
WHERE e.id = ?`, row.extensionID.Int64).Scan(&ownerPackage, &ownerKey, &ownerURL, &ownerAPK)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("source %d %s current extension owner could not be verified; left unchanged", item.SourceID, item.URL))
				continue
			}
			if ownerPackage != item.PackageName {
				warnings = append(warnings, fmt.Sprintf("source %d %s current extension package conflicts with its snapshot; left unchanged", item.SourceID, item.URL))
				continue
			}
			if ownerKey == "" {
				if ownerURL == "local:sideload" {
					if ownerAPK == "" {
						ownerKey = repository.SideloadRepositoryKey
					}
				} else {
					ownerKey, _ = repository.RepositoryIdentityKey(ownerURL)
				}
			}
			if ownerKey != item.RepositoryKey {
				// Preserve the backed-up origin but detach the package row now
				// owned by another repository.
				detachExtension = true
			}
		}
		var extensionIDArg any
		if row.extensionID.Valid {
			extensionIDArg = row.extensionID.Int64
		}
		result, err := db.ExecContext(ctx, `
UPDATE media_sources
SET package_name = ?,
    extension_id = CASE WHEN ? THEN NULL ELSE extension_id END,
    repository_key = COALESCE(repository_key, ?),
    repository_name = CASE WHEN COALESCE(repository_name, '') = '' THEN ? ELSE repository_name END,
    extension_name = CASE WHEN COALESCE(extension_name, '') = '' THEN ? ELSE extension_name END
WHERE id = ?
  AND kind = 'extension'
  AND external_id = ?
  AND (legacy_source_id = ? OR legacy_source_id IS NULL)
  AND (package_name = '' OR package_name = ?)
  AND (repository_key IS NULL OR repository_key = ?)
  AND extension_id IS ?`,
			item.PackageName, detachExtension, item.RepositoryKey, nullablePortableName(item.RepositoryName),
			item.ExtensionName, row.id, item.URL, item.SourceID, item.PackageName, item.RepositoryKey, extensionIDArg)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("source %d %s provenance could not be saved: %v", item.SourceID, item.URL, err))
			continue
		}
		affected, err := result.RowsAffected()
		if err != nil || affected != 1 {
			warnings = append(warnings, fmt.Sprintf("source %d %s provenance changed during restore; left unchanged", item.SourceID, item.URL))
		}
	}
	return warnings
}

func restorePortableSourceVariants(ctx context.Context, db *sql.DB, archive *backup.MokuArchive) []string {
	if archive == nil || archive.Manifest.Version < 3 || len(archive.SourceVariants) == 0 {
		return nil
	}
	var warnings []string
	for _, item := range archive.SourceVariants {
		var ownerID int64
		var ownerURL, ownerKey, ownerAPK string
		ownerErr := db.QueryRowContext(ctx, `
SELECT e.id, r.index_url, COALESCE(r.repository_key, ''), e.apk_url
FROM extensions e
JOIN repositories r ON r.id = e.repository_id
WHERE e.package_name = ?
LIMIT 1`, item.PackageName).Scan(&ownerID, &ownerURL, &ownerKey, &ownerAPK)
		hasOwner := ownerErr == nil
		if ownerErr != nil && ownerErr != sql.ErrNoRows {
			warnings = append(warnings, fmt.Sprintf("source variant %s/%d owner lookup failed: %v", item.PackageName, item.SourceID, ownerErr))
			continue
		}
		if hasOwner && ownerKey == "" {
			if ownerURL == "local:sideload" {
				if ownerAPK == "" {
					ownerKey = repository.SideloadRepositoryKey
				}
			} else {
				ownerKey, _ = repository.RepositoryIdentityKey(ownerURL)
			}
		}
		exactOwner := hasOwner && ownerKey == item.RepositoryKey
		extensionID := any(nil)
		if exactOwner {
			extensionID = ownerID
		}

		var existingKey string
		var existingExtensionID sql.NullInt64
		existingErr := db.QueryRowContext(ctx, `
SELECT COALESCE(repository_key, ''), extension_id
FROM extension_source_variants
WHERE package_name = ? AND source_id = ?`, item.PackageName, item.SourceID).Scan(&existingKey, &existingExtensionID)
		if existingErr != nil && existingErr != sql.ErrNoRows {
			warnings = append(warnings, fmt.Sprintf("source variant %s/%d could not be checked: %v", item.PackageName, item.SourceID, existingErr))
			continue
		}
		if existingKey != "" && existingKey != item.RepositoryKey {
			warnings = append(warnings, fmt.Sprintf("source variant %s/%d belongs to another repository and was left unchanged", item.PackageName, item.SourceID))
			continue
		}
		if existingExtensionID.Valid {
			var currentOwnerURL, currentOwnerKey, currentOwnerAPK string
			err := db.QueryRowContext(ctx, `
SELECT r.index_url, COALESCE(r.repository_key, ''), e.apk_url
FROM extensions e
JOIN repositories r ON r.id = e.repository_id
WHERE e.id = ? AND e.package_name = ?`, existingExtensionID.Int64, item.PackageName).
				Scan(&currentOwnerURL, &currentOwnerKey, &currentOwnerAPK)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("source variant %s/%d has an unverifiable existing owner; left unchanged", item.PackageName, item.SourceID))
				continue
			}
			if currentOwnerKey == "" {
				if currentOwnerURL == "local:sideload" {
					if currentOwnerAPK == "" {
						currentOwnerKey = repository.SideloadRepositoryKey
					}
				} else {
					currentOwnerKey, _ = repository.RepositoryIdentityKey(currentOwnerURL)
				}
			}
			if currentOwnerKey != item.RepositoryKey {
				if existingKey == item.RepositoryKey {
					// Its stored snapshot proves the historical owner; detach
					// this variant from the extension row that has moved away.
					extensionID = nil
					exactOwner = false
				} else {
					warnings = append(warnings, fmt.Sprintf("source variant %s/%d is already linked to another repository; left unchanged", item.PackageName, item.SourceID))
					continue
				}
			}
		}

		available := exactOwner && item.Available
		result, err := db.ExecContext(ctx, `
INSERT INTO extension_source_variants
    (package_name, source_id, extension_id, repository_key, name, lang, icon_url,
     content_type, supports_latest, base_url, is_preferred, available, updated_at)
VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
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
    available = excluded.available,
    updated_at = CURRENT_TIMESTAMP
WHERE extension_source_variants.repository_key IS NULL
   OR extension_source_variants.repository_key = excluded.repository_key`,
			item.PackageName, item.SourceID, extensionID, item.RepositoryKey, item.Name,
			item.Lang, item.IconURL, item.ContentType, item.SupportsLatest, item.BaseURL,
			item.IsPreferred, available)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("source variant %s/%d could not be restored: %v", item.PackageName, item.SourceID, err))
			continue
		}
		affected, err := result.RowsAffected()
		if err != nil || affected != 1 {
			warnings = append(warnings, fmt.Sprintf("source variant %s/%d conflicted during restore; left unchanged", item.PackageName, item.SourceID))
		}
	}
	return warnings
}
