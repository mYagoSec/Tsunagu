package backup

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"

	"tsunagu/backend/internal/backup/mihonpb"
)

const (
	MokuArchiveFormat   = "moku-library-backup"
	MokuArchiveVersion  = 1
	maxMokuArchiveBytes = 256 << 20
	maxExpandedBytes    = 256 << 20
	maxBackupBytes      = 64 << 20
	maxManifestBytes    = 8 << 20
	maxCoverBytes       = 16 << 20
	maxCoverCount       = 2000
)

type MokuArchiveManifest struct {
	Format       string                 `json:"format"`
	Version      int                    `json:"version"`
	BackupSHA256 string                 `json:"backupSha256"`
	Covers       []MokuArchiveCoverInfo `json:"covers"`
}

type MokuArchiveCoverInfo struct {
	SourceID int64  `json:"sourceId"`
	URL      string `json:"url"`
	Title    string `json:"title,omitempty"`
	File     string `json:"file"`
	SHA256   string `json:"sha256"`
}

type MokuArchiveCover struct {
	SourceID int64
	URL      string
	Title    string
	File     string
	SHA256   string
	Ext      string
	Bytes    []byte
}

type MokuArchive struct {
	Backup      *mihonpb.Backup
	BackupBytes []byte
	Covers      []MokuArchiveCover
	Manifest    MokuArchiveManifest
}

// ReadMokuArchive validates a self-contained .mokubackup archive. The embedded
// .tachibk remains an ordinary Mihon backup; cover images are an optional,
// integrity-checked companion mapped by the original source ID and entry URL.
func ReadMokuArchive(raw []byte) (*MokuArchive, error) {
	if len(raw) == 0 || len(raw) > maxMokuArchiveBytes {
		return nil, fmt.Errorf("Moku backup archive has an invalid size")
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("invalid Moku backup ZIP: %w", err)
	}
	if len(zr.File) < 2 || len(zr.File) > maxCoverCount+3 {
		return nil, fmt.Errorf("Moku backup archive has an invalid number of files")
	}

	files := make(map[string][]byte, len(zr.File))
	var expanded int64
	for _, zf := range zr.File {
		name := zf.Name
		if zf.FileInfo().IsDir() {
			if name != "covers/" {
				return nil, fmt.Errorf("unexpected directory in Moku backup: %q", name)
			}
			continue
		}
		if zf.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("symbolic links are not allowed in Moku backups")
		}
		if _, exists := files[name]; exists {
			return nil, fmt.Errorf("duplicate ZIP entry %q", name)
		}
		limit := uint64(maxCoverBytes)
		switch name {
		case "backup.tachibk":
			limit = maxBackupBytes
		case "manifest.json":
			limit = maxManifestBytes
		default:
			if !validMokuCoverPath(name) {
				return nil, fmt.Errorf("unexpected file in Moku backup: %q", name)
			}
		}
		if zf.UncompressedSize64 > limit {
			return nil, fmt.Errorf("ZIP entry %q exceeds its size limit", name)
		}
		expanded += int64(zf.UncompressedSize64)
		if expanded > maxExpandedBytes {
			return nil, fmt.Errorf("Moku backup expands beyond the allowed size")
		}
		rc, err := zf.Open()
		if err != nil {
			return nil, fmt.Errorf("open ZIP entry %q: %w", name, err)
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, int64(limit)+1))
		closeErr := rc.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read ZIP entry %q: %w", name, readErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close ZIP entry %q: %w", name, closeErr)
		}
		if uint64(len(data)) != zf.UncompressedSize64 || uint64(len(data)) > limit {
			return nil, fmt.Errorf("ZIP entry %q has an inconsistent size", name)
		}
		files[name] = data
	}

	backupBytes, ok := files["backup.tachibk"]
	if !ok {
		return nil, fmt.Errorf("Moku backup is missing backup.tachibk")
	}
	manifestBytes, ok := files["manifest.json"]
	if !ok {
		return nil, fmt.Errorf("Moku backup is missing manifest.json")
	}

	var manifest MokuArchiveManifest
	dec := json.NewDecoder(bytes.NewReader(manifestBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("invalid Moku backup manifest: %w", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("manifest contains trailing data")
	}
	if manifest.Format != MokuArchiveFormat || manifest.Version != MokuArchiveVersion {
		return nil, fmt.Errorf("unsupported Moku backup format or version")
	}
	if len(manifest.Covers) > maxCoverCount {
		return nil, fmt.Errorf("manifest contains too many covers")
	}
	if !isSHA256(manifest.BackupSHA256) || sha256Hex(backupBytes) != strings.ToLower(manifest.BackupSHA256) {
		return nil, fmt.Errorf("embedded .tachibk checksum does not match the manifest")
	}
	backup, err := ReadMihonBytes(backupBytes)
	if err != nil {
		return nil, fmt.Errorf("embedded .tachibk is invalid: %w", err)
	}

	identities := make(map[string]int, len(backup.Manga))
	for _, manga := range backup.Manga {
		if manga == nil || manga.Source == 0 || manga.Url == "" {
			continue
		}
		key := mokuCoverIdentity(manga.Source, manga.Url)
		identities[key]++
	}

	covers := make([]MokuArchiveCover, 0, len(manifest.Covers))
	seenIdentity := make(map[string]struct{}, len(manifest.Covers))
	seenFiles := make(map[string]struct{}, len(manifest.Covers))
	declaredFiles := map[string]struct{}{"backup.tachibk": {}, "manifest.json": {}}
	for _, item := range manifest.Covers {
		if item.SourceID <= 0 || item.URL == "" || len(item.URL) > 4096 {
			return nil, fmt.Errorf("cover entry has an invalid source identity")
		}
		identity := mokuCoverIdentity(item.SourceID, item.URL)
		if identities[identity] != 1 {
			return nil, fmt.Errorf("cover identity sourceId=%d URL=%q does not match exactly one backup entry", item.SourceID, item.URL)
		}
		if _, exists := seenIdentity[identity]; exists {
			return nil, fmt.Errorf("duplicate cover identity sourceId=%d URL=%q", item.SourceID, item.URL)
		}
		seenIdentity[identity] = struct{}{}
		if !validMokuCoverPath(item.File) {
			return nil, fmt.Errorf("invalid cover file path %q", item.File)
		}
		if _, exists := seenFiles[item.File]; exists {
			return nil, fmt.Errorf("duplicate cover file %q", item.File)
		}
		seenFiles[item.File] = struct{}{}
		if !isSHA256(item.SHA256) {
			return nil, fmt.Errorf("cover %q has an invalid SHA-256 checksum", item.File)
		}
		data, ok := files[item.File]
		if !ok {
			return nil, fmt.Errorf("cover file %q is missing from the archive", item.File)
		}
		if sha256Hex(data) != strings.ToLower(item.SHA256) {
			return nil, fmt.Errorf("cover file %q failed SHA-256 verification", item.File)
		}
		ext := strings.ToLower(path.Ext(item.File))
		if !validCoverImage(data, ext) {
			return nil, fmt.Errorf("cover file %q is not a valid supported image", item.File)
		}
		declaredFiles[item.File] = struct{}{}
		covers = append(covers, MokuArchiveCover{
			SourceID: item.SourceID,
			URL: item.URL,
			Title: item.Title,
			File: item.File,
			SHA256: strings.ToLower(item.SHA256),
			Ext: ext,
			Bytes: data,
		})
	}
	if len(declaredFiles) != len(files) {
		return nil, fmt.Errorf("archive contains files not declared in the manifest")
	}

	return &MokuArchive{
		Backup: backup,
		BackupBytes: backupBytes,
		Covers: covers,
		Manifest: manifest,
	}, nil
}

func validMokuCoverPath(name string) bool {
	if !strings.HasPrefix(name, "covers/") || strings.Contains(name, "\\") {
		return false
	}
	rest := strings.TrimPrefix(name, "covers/")
	if rest == "" || strings.Contains(rest, "/") || path.Clean(name) != name {
		return false
	}
	switch strings.ToLower(path.Ext(rest)) {
	case ".jpg", ".jpeg", ".png", ".webp", ".gif":
		return true
	default:
		return false
	}
}

func validCoverImage(data []byte, ext string) bool {
	switch ext {
	case ".jpg", ".jpeg":
		return len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff
	case ".png":
		return len(data) >= 8 && bytes.Equal(data[:8], []byte{137, 80, 78, 71, 13, 10, 26, 10})
	case ".gif":
		return len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a")
	case ".webp":
		return len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP"
	default:
		return false
	}
}

func isSHA256(value string) bool {
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func mokuCoverIdentity(sourceID int64, url string) string {
	return strconv.FormatInt(sourceID, 10) + "\x1f" + url
}
