package rest

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/localsource"
)

const DownloadFolderPathPathPrefix = "/api/library/download-folder-path/"

type DownloadFolderPathHandler struct {
	Q *sqlcgen.Queries
}

type downloadFolderPathResponse struct {
	FolderPath *string `json:"folderPath"`
}

func (h *DownloadFolderPathHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h == nil || h.Q == nil {
		http.Error(w, "download folder lookup is unavailable", http.StatusInternalServerError)
		return
	}

	rawID := strings.TrimPrefix(r.URL.Path, DownloadFolderPathPathPrefix)
	if rawID == "" || strings.Contains(rawID, "/") || strings.Contains(rawID, "\\") {
		http.Error(w, "expected a positive media ID", http.StatusBadRequest)
		return
	}
	mediaID, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || mediaID <= 0 {
		http.Error(w, "expected a positive media ID", http.StatusBadRequest)
		return
	}

	rows, err := h.Q.AnyDownloadedPathByMediaIDs(r.Context(), []int64{mediaID})
	if err != nil {
		http.Error(w, "could not resolve download folder", http.StatusInternalServerError)
		return
	}

	var folderPath *string
	for _, row := range rows {
		if row.MediaID != mediaID || !row.LocalPath.Valid || row.LocalPath.String == "" {
			continue
		}
		if folder, ok := localsource.DownloadFolderFromPath(row.ContentType, row.LocalPath.String); ok {
			folderPath = &folder
		}
		break
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(downloadFolderPathResponse{FolderPath: folderPath})
}
