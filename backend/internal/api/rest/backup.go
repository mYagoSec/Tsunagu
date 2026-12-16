package rest

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tsunagu/backend/internal/backup"
	"tsunagu/backend/internal/backup/mihonpb"
	"tsunagu/backend/internal/config"
	"tsunagu/backend/internal/db/sqlcgen"
)

const importTimeout = 30 * time.Minute
const maxBackupUploadBytes = 256 << 20

type BackupImportHandler struct {
	Q   *sqlcgen.Queries
	DB  *sql.DB
	Cfg *config.Store
	CoverCacheDir string
	// Rerank runs after an import; imported titles arrive unranked, and an unranked title passes every content filter.
	Rerank func()
}

func (h *BackupImportHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBackupUploadBytes+(1<<20))
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		http.Error(w, "invalid upload or file exceeds the size limit", http.StatusBadRequest)
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "missing file field", http.StatusBadRequest)
		return
	}
	defer file.Close()

	ext := strings.ToLower(filepath.Ext(header.Filename))
	if ext != ".tachibk" && ext != ".mokubackup" {
		http.Error(w, "expected a .tachibk or .mokubackup file", http.StatusBadRequest)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxBackupUploadBytes+1))
	if err != nil {
		http.Error(w, "could not read uploaded backup", http.StatusBadRequest)
		return
	}
	if len(raw) == 0 || len(raw) > maxBackupUploadBytes {
		http.Error(w, "backup file exceeds the size limit", http.StatusBadRequest)
		return
	}

	var (
		b       *mihonpb.Backup
		archive *backup.MokuArchive
		toSave  []byte
	)
	if ext == ".mokubackup" {
		archive, err = backup.ReadMokuArchive(raw)
		if err == nil {
			b = archive.Backup
			toSave = archive.BackupBytes
		}
	} else {
		b, err = backup.ReadMihonBytes(raw)
		if err == nil {
			toSave = raw
		}
	}
	if err != nil {
		http.Error(w, fmt.Sprintf("invalid backup file: %v", err), http.StatusBadRequest)
		return
	}

	dir := filepath.Join(h.Cfg.Config().DataDir, "backups")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	name := "import-" + time.Now().Format("20060102-150405.000000000") + ".tachibk"
	dest := filepath.Join(dir, name)
	if err := os.WriteFile(dest, toSave, 0o600); err != nil {
		http.Error(w, "could not save backup", http.StatusInternalServerError)
		return
	}

	// Not the request's context: a client giving up must not cut the import off.
	ictx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), importTimeout)
	defer cancel()
	res, err := backup.ImportDB(ictx, h.DB, b)
	if err != nil {
		_ = os.Remove(dest)
		http.Error(w, fmt.Sprintf("import failed: %v", err), http.StatusInternalServerError)
		return
	}
	if h.Rerank != nil {
		h.Rerank()
	}

	response := map[string]any{
		"mangaImported":      res.MangaImported,
		"mangaSkipped":       res.MangaSkipped,
		"categoriesImported": res.CategoriesImported,
		"trackingImported":   res.TrackingImported,
		"warnings":           res.Warnings,
		"coversImported":     0,
		"coversSkipped":      0,
		"coversUnmatched":    0,
		"coversAmbiguous":    0,
	}
	if archive != nil && len(archive.Covers) > 0 {
		coverResult, coverErr := backup.ApplyMokuArchiveCovers(ictx, h.DB, h.CoverCacheDir, archive)
		if coverErr != nil {
			response["warnings"] = append(res.Warnings, "library imported, but local covers could not be restored: "+coverErr.Error())
		} else {
			response["coversImported"] = coverResult.Imported
			response["coversSkipped"] = coverResult.Skipped
			response["coversUnmatched"] = coverResult.Unmatched
			response["coversAmbiguous"] = coverResult.Ambiguous
			if coverResult.Unmatched > 0 || coverResult.Ambiguous > 0 {
				response["warnings"] = append(res.Warnings, fmt.Sprintf(
					"cover restore: %d unmatched and %d ambiguous entries",
					coverResult.Unmatched, coverResult.Ambiguous,
				))
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

// DatabaseRestoreHandler stages a database snapshot to replace this one on next start.
type DatabaseRestoreHandler struct {
	Cfg *config.Store
}

func (h *DatabaseRestoreHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Libraries with cached pages run to hundreds of MB; stream the part instead of buffering a form.
	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "invalid upload", http.StatusBadRequest)
		return
	}
	for {
		part, err := mr.NextPart()
		if err != nil {
			http.Error(w, "missing file field", http.StatusBadRequest)
			return
		}
		if part.FormName() != "file" {
			part.Close()
			continue
		}
		err = backup.Stage(r.Context(), h.Cfg.Config().DBPath, part)
		part.Close()
		switch {
		case errors.Is(err, backup.ErrNotTsunagu), errors.Is(err, backup.ErrNewer):
			http.Error(w, err.Error(), http.StatusBadRequest)
		case err != nil:
			http.Error(w, fmt.Sprintf("restore failed: %v", err), http.StatusInternalServerError)
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"restartRequired": true})
		}
		return
	}
}
