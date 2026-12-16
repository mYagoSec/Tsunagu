package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type MokuArchiveCoverResult struct {
	Imported   int `json:"coversImported"`
	Skipped    int `json:"coversSkipped"`
	Unmatched  int `json:"coversUnmatched"`
	Ambiguous  int `json:"coversAmbiguous"`
}

// ApplyMokuArchiveCovers associates local image bytes with already-imported
// library titles using the exact source ID + source URL identity from the
// embedded Mihon backup. Existing custom or readable local covers are kept.
func ApplyMokuArchiveCovers(ctx context.Context, db *sql.DB, coverDir string, archive *MokuArchive) (MokuArchiveCoverResult, error) {
	var result MokuArchiveCoverResult
	if archive == nil {
		return result, fmt.Errorf("Moku backup archive is nil")
	}
	if len(archive.Covers) == 0 {
		return result, nil
	}
	if db == nil {
		return result, fmt.Errorf("database is nil")
	}
	if strings.TrimSpace(coverDir) == "" {
		return result, fmt.Errorf("cover cache directory is empty")
	}
	if err := os.MkdirAll(coverDir, 0o755); err != nil {
		return result, fmt.Errorf("create cover cache directory: %w", err)
	}
	coverDir, err := filepath.Abs(coverDir)
	if err != nil {
		return result, fmt.Errorf("resolve cover cache directory: %w", err)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return result, fmt.Errorf("begin cover import: %w", err)
	}
	committed := false
	var created []string
	defer func() {
		if !committed {
			_ = tx.Rollback()
			for _, p := range created {
				_ = os.Remove(p)
			}
		}
	}()

	for _, cover := range archive.Covers {
		if cover.SourceID <= 0 || cover.URL == "" || !isSHA256(cover.SHA256) ||
			sha256Hex(cover.Bytes) != strings.ToLower(cover.SHA256) ||
			!validMokuCoverPath(cover.File) || !validCoverImage(cover.Bytes, strings.ToLower(cover.Ext)) {
			return result, fmt.Errorf("cover %q failed archive validation", cover.File)
		}

		rows, err := tx.QueryContext(ctx, `
SELECT DISTINCT m.id, m.cover_local_path, m.cover_override
FROM media_sources s
JOIN media m ON m.id = s.media_id
LEFT JOIN extensions e ON e.id = s.extension_id
WHERE s.kind = 'extension'
  AND s.external_id = ?
  AND (s.legacy_source_id = ? OR e.source_id = ?)
  AND m.added_at IS NOT NULL
ORDER BY m.id`, cover.URL, cover.SourceID, cover.SourceID)
		if err != nil {
			return result, fmt.Errorf("find library title for source %d: %w", cover.SourceID, err)
		}

		type target struct {
			id         int64
			localPath  sql.NullString
			override   sql.NullString
		}
		var targets []target
		for rows.Next() {
			var item target
			if err := rows.Scan(&item.id, &item.localPath, &item.override); err != nil {
				rows.Close()
				return result, fmt.Errorf("read cover target: %w", err)
			}
			targets = append(targets, item)
		}
		rowsErr := rows.Err()
		closeErr := rows.Close()
		if rowsErr != nil {
			return result, fmt.Errorf("read cover targets: %w", rowsErr)
		}
		if closeErr != nil {
			return result, fmt.Errorf("close cover targets: %w", closeErr)
		}

		switch len(targets) {
		case 0:
			result.Unmatched++
			continue
		case 1:
			// Continue below.
		default:
			result.Ambiguous++
			continue
		}
		item := targets[0]
		if item.override.Valid && strings.TrimSpace(item.override.String) != "" {
			result.Skipped++
			continue
		}
		if item.localPath.Valid && strings.TrimSpace(item.localPath.String) != "" {
			if _, err := os.Stat(item.localPath.String); err == nil {
				result.Skipped++
				continue
			}
		}

		identity := sha256.Sum256([]byte(mokuCoverIdentity(cover.SourceID, cover.URL)))
		fileName := "moku-" + hex.EncodeToString(identity[:12]) + "-" + strings.ToLower(cover.SHA256[:12]) + strings.ToLower(cover.Ext)
		dest := filepath.Join(coverDir, fileName)
		if existing, err := os.ReadFile(dest); err == nil {
			if sha256Hex(existing) != strings.ToLower(cover.SHA256) {
				return result, fmt.Errorf("existing cover file %q has unexpected content", dest)
			}
		} else if !os.IsNotExist(err) {
			return result, fmt.Errorf("inspect cover file %q: %w", dest, err)
		} else {
			tmp, err := os.CreateTemp(coverDir, ".moku-cover-*")
			if err != nil {
				return result, fmt.Errorf("create temporary cover: %w", err)
			}
			tmpName := tmp.Name()
			writeErr := func() error {
				if _, err := tmp.Write(cover.Bytes); err != nil {
					return err
				}
				if err := tmp.Sync(); err != nil {
					return err
				}
				return tmp.Close()
			}()
			if writeErr != nil {
				_ = tmp.Close()
				_ = os.Remove(tmpName)
				return result, fmt.Errorf("write cover file: %w", writeErr)
			}
			if err := os.Rename(tmpName, dest); err != nil {
				_ = os.Remove(tmpName)
				// Another import may have installed the same content concurrently.
				existing, readErr := os.ReadFile(dest)
				if readErr != nil || sha256Hex(existing) != strings.ToLower(cover.SHA256) {
					return result, fmt.Errorf("install cover file %q: %w", dest, err)
				}
			} else {
				created = append(created, dest)
			}
		}

		update, err := tx.ExecContext(ctx, `
UPDATE media
SET cover_local_path = ?
WHERE id = ?
  AND (cover_override IS NULL OR cover_override = '')
  AND (cover_local_path IS ? OR cover_local_path = '')`, dest, item.id, item.localPath)
		if err != nil {
			return result, fmt.Errorf("attach cover to library title %d: %w", item.id, err)
		}
		n, err := update.RowsAffected()
		if err != nil {
			return result, fmt.Errorf("check cover update for library title %d: %w", item.id, err)
		}
		if n == 0 {
			result.Skipped++
			continue
		}
		result.Imported++
	}

	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("commit cover import: %w", err)
	}
	committed = true
	return result, nil
}
