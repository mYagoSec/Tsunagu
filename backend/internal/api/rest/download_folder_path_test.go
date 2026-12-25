package rest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/dbtest"
	"tsunagu/backend/internal/db/sqlcgen"
)

func TestDownloadFolderPathHandlerReturnsPathOnlyOnDemand(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "download-folder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx := context.Background()

	for _, item := range []struct {
		id          int64
		externalID  string
		contentType string
	}{
		{id: 1, externalID: "local:manga", contentType: "manga"},
		{id: 2, externalID: "local:empty", contentType: "manga"},
	} {
		if _, err := conn.ExecContext(ctx, `INSERT INTO media (id, extension_name, external_id, content_type, title)
			VALUES (?, 'Local', ?, ?, ?)`, item.id, item.externalID, item.contentType, item.externalID); err != nil {
			t.Fatal(err)
		}
	}
	if err := dbtest.AttachMissingSources(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO chapters (id, media_id, source_id, external_id)
		VALUES (101, 1, 1, 'chapter-1')`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO manga_pages (chapter_id, page_number, local_path)
		VALUES (101, 1, ?)`, filepath.Join("library", "manga", "Title", "Chapter 1", "001.jpg")); err != nil {
		t.Fatal(err)
	}

	handler := &DownloadFolderPathHandler{Q: sqlcgen.New(conn)}
	request := func(mediaID string) (*httptest.ResponseRecorder, error) {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, DownloadFolderPathPathPrefix+mediaID, nil)
		handler.ServeHTTP(recorder, req)
		return recorder, nil
	}

	recorder, err := request("1")
	if err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	var response downloadFolderPathResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.FolderPath == nil || *response.FolderPath != filepath.Join("library", "manga", "Title") {
		t.Fatalf("folderPath = %#v, want %q", response.FolderPath, filepath.Join("library", "manga", "Title"))
	}

	recorder, err = request("2")
	if err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("empty title status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.FolderPath != nil {
		t.Fatalf("empty title folderPath = %q, want null", *response.FolderPath)
	}
}

func TestDownloadFolderPathHandlerRejectsInvalidRequests(t *testing.T) {
	handler := &DownloadFolderPathHandler{Q: sqlcgen.New(nil)}
	for _, tc := range []struct {
		name   string
		method string
		path   string
		want   int
	}{
		{name: "method", method: http.MethodPost, path: DownloadFolderPathPathPrefix + "1", want: http.StatusMethodNotAllowed},
		{name: "missing id", method: http.MethodGet, path: DownloadFolderPathPathPrefix, want: http.StatusBadRequest},
		{name: "invalid id", method: http.MethodGet, path: DownloadFolderPathPathPrefix + "0", want: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, tc.path, nil)
			handler.ServeHTTP(recorder, req)
			if recorder.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", recorder.Code, tc.want, recorder.Body.String())
			}
		})
	}
}
