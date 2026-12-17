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
	covers, err := exportPortableCovers(ctx, h.DB, library, h.CoverCacheDir)
	if err != nil {
		http.Error(w, fmt.Sprintf("could not export local covers: %v", err), http.StatusInternalServerError)
		return
	}

	raw, err := backup.WriteMokuArchive(libraryBytes, covers, repositories, extensions, request.Settings)
	if err != nil {
		http.Error(w, fmt.Sprintf("could not build portable Moku backup: %v", err), http.StatusInternalServerError)
		return
	}
	filename := "moku-full-backup-" + time.Now().Format("20060102-150405") + ".mokubackup"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+filename+"\"")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(raw)))
	w.Header().Set("X-Moku-Backup-Version", "2")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func exportPortableRepositories(ctx context.Context, db *sql.DB) ([]backup.MokuArchiveRepositoryInfo, error) {
	rows, err := db.QueryContext(ctx, `
SELECT index_url, COALESCE(name, ''), content_type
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
		if err := rows.Scan(&item.IndexURL, &item.Name, &item.ContentType); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func exportPortableExtensions(ctx context.Context, db *sql.DB, extensionDir, jarCacheDir string) ([]backup.MokuArchiveExtension, error) {
	rows, err := db.QueryContext(ctx, `
SELECT e.package_name, e.name, e.version, COALESCE(e.installed_version, ''),
       e.content_type, e.lang, e.source_id, r.index_url, e.enabled, COALESCE(e.jar_path, '')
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
		var jarPath string
		if err := rows.Scan(
			&item.PackageName, &item.Name, &item.Version, &item.InstalledVersion,
			&item.ContentType, &item.Lang, &item.SourceID, &item.RepositoryIndexURL,
			&item.Enabled, &jarPath,
		); err != nil {
			return nil, err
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
	var id int64
	err := db.QueryRowContext(ctx, "SELECT id FROM repositories WHERE index_url = ?", item.IndexURL).Scan(&id)
	if err == nil {
		if item.Name != "" {
			_, err = db.ExecContext(ctx, "UPDATE repositories SET name = ?, content_type = ? WHERE id = ?", item.Name, item.ContentType, id)
		}
		return id, err
	}
	if err != sql.ErrNoRows {
		return 0, err
	}
	err = db.QueryRowContext(ctx, `
INSERT INTO repositories (index_url, name, content_type)
VALUES (?, ?, ?)
RETURNING id`, item.IndexURL, nullablePortableName(item.Name), item.ContentType).Scan(&id)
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
		return id, nil
	}
	if err != sql.ErrNoRows {
		return 0, err
	}
	err = db.QueryRowContext(ctx, `
INSERT INTO repositories (index_url, name, content_type)
VALUES ('local:sideload', 'Sideloaded', 'manga')
RETURNING id`).Scan(&id)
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
	for _, repo := range archive.Manifest.Repositories {
		id, err := ensurePortableRepository(ctx, db, repo)
		if err != nil {
			stats.warnings = append(stats.warnings, fmt.Sprintf("repository %s could not be restored: %v", repo.IndexURL, err))
			continue
		}
		repositoryIDs[repo.IndexURL] = id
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
		repositoryID := sideloadID
		if id, ok := repositoryIDs[item.RepositoryIndexURL]; ok {
			repositoryID = id
		}
		var repositoryVersion, apkURL string
		var jarURL, baseURL sql.NullString
		_ = db.QueryRowContext(ctx, "SELECT version, apk_url, jar_url, base_url FROM extensions WHERE package_name = ?", item.PackageName).Scan(&repositoryVersion, &apkURL, &jarURL, &baseURL)
		versionToStore := item.Version
		if repositoryVersion != "" && item.RepositoryIndexURL != "local:sideload" {
			versionToStore = repositoryVersion
		}
		installedVersionToStore := portableInstalledVersion(item)
		installed := false
		binaryPath := ""
		// Remove any cached/runtime copy first. The sandbox considers same-sized
		// files up to date, which is not sufficient for restoring an exact backup.
		if clientErr == nil {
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
			_, err := q.UpsertSideloadedExtension(ctx, sqlcgen.UpsertSideloadedExtensionParams{
				RepositoryID: sideloadID, PackageName: item.PackageName, Name: item.Name,
				Version: item.Version, ContentType: item.ContentType, Lang: item.Lang,
			})
			if err != nil {
				stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s metadata could not be saved: %v", item.PackageName, err))
				stats.failed++
				continue
			}
			installed = true
		case item.RepositoryIndexURL != "" && item.RepositoryIndexURL != "local:sideload":
			_, ok := repositoryIDs[item.RepositoryIndexURL]
			if !ok {
				stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s has no archived binary and its repository was unavailable", item.PackageName))
				stats.failed++
				continue
			}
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
			_, err := db.ExecContext(ctx, `
UPDATE extensions
SET repository_id = ?, name = ?, version = ?, content_type = ?, lang = ?,
    apk_url = ?, jar_url = ?, base_url = ?,
    installed = TRUE, enabled = ?, installed_version = ?, source_id = ?,
    jar_path = CASE WHEN ? != '' THEN ? ELSE jar_path END
WHERE package_name = ?`,
				repositoryID, item.Name, versionToStore, item.ContentType, item.Lang,
				apkURL, jarURL, baseURL, item.Enabled, installedVersionToStore, item.SourceID,
				binaryPath, binaryPath, item.PackageName)
			if err != nil {
				stats.warnings = append(stats.warnings, fmt.Sprintf("extension %s was installed but its original metadata could not be restored: %v", item.PackageName, err))
				stats.failed++
				continue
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
