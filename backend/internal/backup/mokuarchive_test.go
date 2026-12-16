package backup

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/backup/mihonpb"
)

func makeMokuArchiveFixture(t *testing.T, cover []byte, coverPath, coverURL string, sourceID int64) []byte {
	t.Helper()
	dir := t.TempDir()
	backupPath := filepath.Join(dir, "backup.tachibk")
	input := &mihonpb.Backup{Manga: []*mihonpb.BackupManga{{
		Source: sourceID, Url: "/series/one", Title: "Example",
	}}}
	if err := WriteMihonFile(backupPath, input); err != nil {
		t.Fatal(err)
	}
	backupBytes, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatal(err)
	}
	backupSum := sha256.Sum256(backupBytes)
	coverSum := sha256.Sum256(cover)
	manifest := MokuArchiveManifest{
		Format: MokuArchiveFormat,
		Version: MokuArchiveVersion,
		BackupSHA256: hex.EncodeToString(backupSum[:]),
		Covers: []MokuArchiveCoverInfo{{
			SourceID: sourceID, URL: coverURL, Title: "Example",
			File: coverPath, SHA256: hex.EncodeToString(coverSum[:]),
		}},
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for name, data := range map[string][]byte{
		"backup.tachibk": backupBytes,
		"manifest.json": manifestBytes,
		coverPath: cover,
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestReadMokuArchive(t *testing.T) {
	image := append([]byte{137, 80, 78, 71, 13, 10, 26, 10}, []byte("test-png-payload")...)
	raw := makeMokuArchiveFixture(t, image, "covers/cover.png", "/series/one", 123)
	got, err := ReadMokuArchive(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Backup.Manga) != 1 || len(got.Covers) != 1 {
		t.Fatalf("backup entries=%d covers=%d", len(got.Backup.Manga), len(got.Covers))
	}
	if got.Covers[0].SourceID != 123 || got.Covers[0].URL != "/series/one" || !bytes.Equal(got.Covers[0].Bytes, image) {
		t.Fatalf("unexpected cover mapping: %+v", got.Covers[0])
	}
}

func TestReadMokuArchiveRejectsMismatchedIdentity(t *testing.T) {
	image := append([]byte{137, 80, 78, 71, 13, 10, 26, 10}, []byte("test")...)
	raw := makeMokuArchiveFixture(t, image, "covers/cover.png", "/different-series", 123)
	if _, err := ReadMokuArchive(raw); err == nil {
		t.Fatal("expected a mismatched source identity to be rejected")
	}
}

func TestReadMokuArchiveRejectsInvalidImage(t *testing.T) {
	raw := makeMokuArchiveFixture(t, []byte("not an image"), "covers/cover.png", "/series/one", 123)
	if _, err := ReadMokuArchive(raw); err == nil {
		t.Fatal("expected invalid image bytes to be rejected")
	}
}

func TestReadMokuArchiveRejectsPathTraversal(t *testing.T) {
	image := append([]byte{137, 80, 78, 71, 13, 10, 26, 10}, []byte("test")...)
	raw := makeMokuArchiveFixture(t, image, "covers/../cover.png", "/series/one", 123)
	if _, err := ReadMokuArchive(raw); err == nil {
		t.Fatal("expected path traversal to be rejected")
	}
}
