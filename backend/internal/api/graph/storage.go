package graph

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"tsunagu/backend/internal/api/graph/model"
	"tsunagu/backend/internal/backup"
	"tsunagu/backend/internal/image"
)

// storageInfoCacheTTL bounds how often the directory walks below re-run.
const storageInfoCacheTTL = 20 * time.Second

func (r *Resolver) storageInfoModel() (*model.StorageInfo, error) {
	return r.cachedStorageInfo(r.buildStorageInfo)
}

type diskStatsFunc func(path string) (totalBytes, freeBytes int64, err error)

// existingDirectoryAncestor resolves a directory that may not have been created
// yet to its nearest existing parent. Disk capacity belongs to the containing
// volume, so this is sufficient until the downloads directory is created.
func existingDirectoryAncestor(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("directory path is empty")
	}
	candidate := filepath.Clean(path)
	for {
		info, err := os.Stat(candidate)
		if err == nil {
			if !info.IsDir() {
				return "", fmt.Errorf("%q is not a directory", candidate)
			}
			return candidate, nil
		}
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("inspect directory %q: %w", candidate, err)
		}
		// Do not mistake a broken symlink for a missing directory underneath
		// its parent: its eventual target volume cannot be inferred safely.
		if linkInfo, linkErr := os.Lstat(candidate); linkErr == nil && linkInfo.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("directory %q is a broken symlink", candidate)
		}
		parent := filepath.Dir(candidate)
		if parent == candidate {
			return "", fmt.Errorf("no existing directory ancestor for %q: %w", path, err)
		}
		candidate = parent
	}
}

func diskStatsForDirectory(path string, stats diskStatsFunc) (totalBytes, freeBytes int64, err error) {
	existing, err := existingDirectoryAncestor(path)
	if err != nil {
		return 0, 0, err
	}
	return stats(existing)
}

// storageDiskStats keeps the library summary tied to MediaDir while measuring
// queue capacity on the actual DownloadsDir volume. If DownloadsDir does not
// exist yet, it checks the nearest existing parent on that same volume.
func storageDiskStats(mediaDir, downloadsDir string, stats diskStatsFunc) (mediaTotal, mediaFree, downloadsFree int64, err error) {
	mediaTotal, mediaFree, err = diskStatsForDirectory(mediaDir, stats)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("media disk stats: %w", err)
	}
	if filepath.Clean(downloadsDir) == filepath.Clean(mediaDir) {
		return mediaTotal, mediaFree, mediaFree, nil
	}
	_, downloadsFree, err = diskStatsForDirectory(downloadsDir, stats)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("downloads disk stats: %w", err)
	}
	return mediaTotal, mediaFree, downloadsFree, nil
}


// cachedStorageInfo keeps the refresh under one lock: concurrent callers share a
// single directory walk, and an invalidation cannot be overwritten by an older
// refresh that finishes after a clear or relocation.
func (r *Resolver) cachedStorageInfo(compute func() (*model.StorageInfo, error)) (*model.StorageInfo, error) {
	r.storageInfoMu.Lock()
	defer r.storageInfoMu.Unlock()

	if r.storageInfoCache != nil && time.Since(r.storageInfoCacheAt) < storageInfoCacheTTL {
		return r.storageInfoCache, nil
	}
	info, err := compute()
	if err != nil {
		return nil, err
	}
	r.storageInfoCache = info
	r.storageInfoCacheAt = time.Now()
	return info, nil
}

func (r *Resolver) buildStorageInfo() (*model.StorageInfo, error) {
	c := r.Cfg.Config()
	cats := r.storageCats()
	out := make([]*model.StorageCategory, len(cats))
	errs := make([]error, len(cats))
	var wg sync.WaitGroup
	for i, cat := range cats {
		wg.Add(1)
		go func(i int, cat storageCat) {
			defer wg.Done()
			var b int64
			var n int
			var err error
			if cat.key == "downloads" {
				b, n, err = r.downloadsSizeCount()
			} else {
				b, n, err = pathSizeCount(cat.key, cat.path)
			}
			if err != nil {
				errs[i] = fmt.Errorf("sizing %s: %w", cat.key, err)
				return
			}
			out[i] = &model.StorageCategory{
				Key: cat.key, Label: cat.label, Path: cat.path,
				Bytes: float64(b), FileCount: int32(n), Clearable: cat.clearable,
			}
		}(i, cat)
	}
	wg.Wait()

	var used int64
	for i, err := range errs {
		if err != nil {
			return nil, err
		}
		used += int64(out[i].Bytes)
	}

	total, free, downloadsFree, err := storageDiskStats(r.MediaDir, r.Dm.DownloadsDir(), diskStats)
	if err != nil {
		return nil, err
	}
	// DataDir/DBPath are often unset or relative; resolve against media dir.
	dataDir := c.DataDir
	if dataDir == "" {
		dataDir = r.MediaDir
	} else if abs, err := filepath.Abs(dataDir); err == nil {
		dataDir = abs
	}
	dbPath := c.DBPath
	if abs, err := filepath.Abs(dbPath); err == nil {
		dbPath = abs
	}
	info := &model.StorageInfo{
		UsedBytes:    float64(used),
		TotalBytes:   float64(total),
		FreeBytes:          float64(free),
		DownloadsFreeBytes: float64(downloadsFree),
		DataDir:      dataDir,
		MediaDir:     r.MediaDir,
		DatabasePath: dbPath,
		Categories:   out,
	}

	return info, nil
}

func (r *Resolver) invalidateStorageInfoCache() {
	r.storageInfoMu.Lock()
	r.storageInfoCache = nil
	r.storageInfoMu.Unlock()
}

func toDatabaseBackup(b backup.Info) *model.DatabaseBackup {
	return &model.DatabaseBackup{
		Name:      b.Name,
		Path:      b.Path,
		Bytes:     float64(b.Bytes),
		CreatedAt: b.CreatedAt.UTC().Format(time.RFC3339),
		Kind:      b.Kind,
	}
}

func dirSizeCount(root string) (int64, int, error) {
	var total int64
	var count int
	err := filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if !info.IsDir() {
			total += info.Size()
			count++
		}
		return nil
	})
	if os.IsNotExist(err) {
		return 0, 0, nil
	}
	return total, count, err
}

type storageCat struct {
	key       string
	label     string
	path      string
	clearable bool
}

func (r *Resolver) storageCats() []storageCat {
	c := r.Cfg.Config()
	media := r.MediaDir
	return []storageCat{
		{"database", "Database", c.DBPath, false},
		{"covers", "Cover cache", filepath.Join(media, "covers"), true},
		{"icons", "Extension icons", filepath.Join(media, "icons"), true},
		{"localSource", "Local source", filepath.Join(media, "local"), false},
		{"downloads", "Downloads", r.Dm.DownloadsDir(), false},
		{"jarCache", "Extension jar cache", c.JarCacheDir, true},
		{"extensions", "Installed extensions", c.SandboxExtDir, false},
		{"pluginStorage", "Extension storage", c.SandboxStorageDir, false},
		{"logs", "Logs", filepath.Join(c.DataDir, "tsunagu.log"), true},
	}
}

func (r *Resolver) downloadsSizeCount() (int64, int, error) {
	var total int64
	var count int
	for _, dir := range r.Dm.DownloadFolders() {
		b, n, err := dirSizeCount(dir)
		if err != nil {
			return 0, 0, err
		}
		total += b
		count += n
	}
	return total, count, nil
}

func pathSizeCount(key, path string) (int64, int, error) {
	if key == "logs" {
		var total int64
		var count int
		for _, p := range []string{path, path + ".old"} {
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				total += info.Size()
				count++
			}
		}
		return total, count, nil
	}
	if key == "database" {
		var total int64
		var count int
		for _, p := range []string{path, path + "-wal", path + "-shm"} {
			if info, err := os.Stat(p); err == nil {
				total += info.Size()
				count++
			}
		}
		return total, count, nil
	}
	return dirSizeCount(path)
}

func (r *Resolver) backupDir() string {
	return filepath.Join(r.Cfg.Config().DataDir, "backups")
}

func (r *Resolver) listBackups() ([]backup.Info, error) {
	return backup.List(r.backupDir())
}

func (r *Resolver) createBackup(ctx context.Context) (backup.Info, error) {
	return backup.CreateSnapshot(ctx, r.DB, r.backupDir())
}

func (r *Resolver) clearCategory(ctx context.Context, key string) error {
	defer r.invalidateStorageInfoCache()
	cats := r.storageCats()
	var cat *storageCat
	for i := range cats {
		if cats[i].key == key {
			cat = &cats[i]
			break
		}
	}
	if cat == nil {
		return fmt.Errorf("unknown storage category %q", key)
	}
	if !cat.clearable {
		return fmt.Errorf("storage category %q cannot be cleared", key)
	}
	switch key {
	case "logs":
		for _, p := range []string{cat.path + ".old"} {
			_ = os.Remove(p)
		}
		f, err := os.OpenFile(cat.path, os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if f != nil {
			_ = f.Close()
		}
		return nil
	default:
		if err := image.ClearDir(cat.path); err != nil {
			return err
		}
	}
	switch key {
	case "covers":
		_ = image.ClearDir(filepath.Join(r.MediaDir, "covers", "remote"))
		if err := r.Q.ClearMediaCoverPaths(ctx); err != nil {
			return err
		}
	case "icons":
		if err := r.Q.ClearExtensionIconPaths(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (r *Resolver) deleteBackup(name string) error {
	if name == "" || strings.ContainsAny(name, "/\\") || (!strings.HasSuffix(name, ".db") && !strings.HasSuffix(name, ".tachibk")) {
		return fmt.Errorf("invalid backup name")
	}
	return backup.Delete(r.backupDir(), name)
}
