package rest

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tsunagu/backend/internal/sandbox"
	"tsunagu/backend/internal/sync"
)

const maxExtensionUpload = 64 << 20

func logExtensionUploadPerf(stage string, started time.Time, err error) {
	status := "success"
	if err != nil {
		status = "error"
	}
	log.Printf("extension_perf operation=install_file stage=%s duration_ms=%d status=%s",
		stage, time.Since(started).Milliseconds(), status)
}

type ExtensionUploadHandler struct {
	Sy *sync.Syncer
	Sc *sandbox.SupervisedClient
}

func (h *ExtensionUploadHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxExtensionUpload)
	stageStarted := time.Now()
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		logExtensionUploadPerf("multipart_parse", stageStarted, err)
		http.Error(w, "invalid upload", http.StatusBadRequest)
		return
	}
	logExtensionUploadPerf("multipart_parse", stageStarted, nil)
	defer r.MultipartForm.RemoveAll()
	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "missing file field", http.StatusBadRequest)
		return
	}
	defer file.Close()

	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(header.Filename)), ".")
	if ext != "apk" && ext != "jar" && ext != "js" {
		http.Error(w, "expected an .apk, .jar or .js file", http.StatusBadRequest)
		return
	}

	stageStarted = time.Now()
	dest, err := h.Sy.SideloadTempPath(ext)
	logExtensionUploadPerf("temp_path_create", stageStarted, err)
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	defer os.Remove(dest)
	stageStarted = time.Now()
	out, err := os.Create(dest)
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	_, err = io.Copy(out, file)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	logExtensionUploadPerf("temporary_file_write", stageStarted, err)
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}

	stageStarted = time.Now()
	c, err := h.Sc.Ensure(r.Context())
	logExtensionUploadPerf("sandbox_ensure", stageStarted, err)
	if err != nil {
		http.Error(w, fmt.Sprintf("sandbox unavailable: %v", err), http.StatusServiceUnavailable)
		return
	}
	stageStarted = time.Now()
	installed, err := h.Sy.InstallExtensionFile(r.Context(), c, dest)
	logExtensionUploadPerf("sideload_register", stageStarted, err)
	if err != nil {
		http.Error(w, fmt.Sprintf("install failed: %v", err), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"packageName": installed.PackageName,
		"name":        installed.Name,
		"contentType": installed.ContentType,
	})
}
