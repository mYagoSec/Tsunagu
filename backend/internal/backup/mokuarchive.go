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
	"tsunagu/backend/internal/repository"
)

const (
	MokuArchiveFormat   = "moku-library-backup"
	MokuArchiveVersion  = 3
	mokuArchiveV2Version = 2
	maxSourceVariantCount = 10000
	maxSourceProvenanceCount = 100000
	maxMokuArchiveBytes = 512 << 20
	maxExpandedBytes    = 768 << 20
	maxBackupBytes      = 128 << 20
	maxManifestBytes    = 8 << 20
	maxCoverBytes       = 16 << 20
	maxCoverCount       = 2000
	maxExtensionBytes   = 64 << 20
	maxExtensionCount   = 250
	maxSettingsBytes    = 8 << 20
	maxRepositoryCount  = 100
)

type MokuArchiveManifest struct {
	Format         string                      `json:"format"`
	Version        int                         `json:"version"`
	BackupSHA256   string                      `json:"backupSha256"`
	Covers         []MokuArchiveCoverInfo      `json:"covers"`
	Repositories   []MokuArchiveRepositoryInfo `json:"repositories,omitempty"`
	Extensions     []MokuArchiveExtensionInfo  `json:"extensions,omitempty"`
	SettingsSHA256  string                            `json:"settingsSha256,omitempty"`
	SourceVariants  []MokuArchiveSourceVariantInfo   `json:"sourceVariants,omitempty"`
	SourceProvenance []MokuArchiveSourceProvenance  `json:"sourceProvenance,omitempty"`
}

type MokuArchiveRepositoryInfo struct {
	RepositoryKey string `json:"repositoryKey,omitempty"`
	IndexURL    string `json:"indexUrl"`
	Name        string `json:"name,omitempty"`
	ContentType string `json:"contentType"`
}

type MokuArchiveExtensionInfo struct {
	RepositoryKey      string `json:"repositoryKey,omitempty"`
	PackageName        string `json:"packageName"`
	Name               string `json:"name"`
	Version            string `json:"version,omitempty"`
	InstalledVersion   string `json:"installedVersion,omitempty"`
	ContentType        string `json:"contentType"`
	Lang               string `json:"lang,omitempty"`
	SourceID           int64  `json:"sourceId,omitempty"`
	RepositoryIndexURL string `json:"repositoryIndexUrl,omitempty"`
	Enabled            bool   `json:"enabled"`
	BinaryFile         string `json:"binaryFile,omitempty"`
	BinarySHA256       string `json:"binarySha256,omitempty"`
	BinaryType         string `json:"binaryType,omitempty"`
}

type MokuArchiveExtension struct {
	MokuArchiveExtensionInfo
	Bytes []byte `json:"-"`
}

type MokuArchiveSourceVariantInfo struct {
	RepositoryKey  string `json:"repositoryKey"`
	PackageName    string `json:"packageName"`
	SourceID       int64  `json:"sourceId"`
	Name           string `json:"name"`
	Lang           string `json:"lang"`
	IconURL        string `json:"iconUrl,omitempty"`
	ContentType    string `json:"contentType"`
	SupportsLatest bool   `json:"supportsLatest"`
	BaseURL        string `json:"baseUrl,omitempty"`
	IsPreferred    bool   `json:"isPreferred"`
	Available      bool   `json:"available"`
}

type MokuArchiveSourceProvenance struct {
	SourceID       int64  `json:"sourceId"`
	URL            string `json:"url"`
	PackageName    string `json:"packageName"`
	RepositoryKey  string `json:"repositoryKey"`
	RepositoryName string `json:"repositoryName,omitempty"`
	ExtensionName  string `json:"extensionName,omitempty"`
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
	Extensions  []MokuArchiveExtension
	Settings         []byte
	SourceVariants   []MokuArchiveSourceVariantInfo
	SourceProvenance []MokuArchiveSourceProvenance
	Manifest         MokuArchiveManifest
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
	if len(zr.File) < 2 || len(zr.File) > maxCoverCount+maxExtensionCount+3 {
		return nil, fmt.Errorf("Moku backup archive has an invalid number of files")
	}

	files := make(map[string][]byte, len(zr.File))
	var expanded int64
	for _, zf := range zr.File {
		name := zf.Name
		if zf.FileInfo().IsDir() {
			if name != "covers/" && name != "extensions/" {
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
		case "settings.json":
			limit = maxSettingsBytes
		default:
			if validMokuExtensionPath(name) {
				limit = maxExtensionBytes
			} else if !validMokuCoverPath(name) {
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
	if manifest.Format != MokuArchiveFormat || (manifest.Version != 1 && manifest.Version != mokuArchiveV2Version && manifest.Version != MokuArchiveVersion) {
		return nil, fmt.Errorf("unsupported Moku backup format or version")
	}
	if manifest.Version == 1 && (len(manifest.Repositories) > 0 || len(manifest.Extensions) > 0 || manifest.SettingsSHA256 != "" || len(manifest.SourceVariants) > 0 || len(manifest.SourceProvenance) > 0) {
		return nil, fmt.Errorf("version 1 Moku backups cannot contain portable app data")
	}
	if manifest.Version == mokuArchiveV2Version && (len(manifest.SourceVariants) > 0 || len(manifest.SourceProvenance) > 0) {
		return nil, fmt.Errorf("version 2 Moku backups cannot contain version 3 source provenance")
	}
	if len(manifest.SourceVariants) > maxSourceVariantCount || len(manifest.SourceProvenance) > maxSourceProvenanceCount {
		return nil, fmt.Errorf("manifest contains too many source variants or provenance records")
	}
	if len(manifest.Repositories) > maxRepositoryCount || len(manifest.Extensions) > maxExtensionCount {
		return nil, fmt.Errorf("Moku backup contains too many repositories or extensions")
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
	repositories := make(map[string]struct{}, len(manifest.Repositories))
	for _, item := range manifest.Repositories {
		if !validRepositoryIndexURL(item.IndexURL) || !validMokuContentType(item.ContentType) {
			return nil, fmt.Errorf("repository entry contains an invalid index URL or content type")
		}
		if _, exists := repositories[item.IndexURL]; exists {
			return nil, fmt.Errorf("duplicate repository URL %q", item.IndexURL)
		}
		repositories[item.IndexURL] = struct{}{}
	}

	extensions := make([]MokuArchiveExtension, 0, len(manifest.Extensions))
	seenPackages := make(map[string]struct{}, len(manifest.Extensions))
	for _, item := range manifest.Extensions {
		if !validMokuPackageName(item.PackageName) || !validMokuContentType(item.ContentType) || item.Name == "" || len(item.Name) > 512 {
			return nil, fmt.Errorf("extension entry contains invalid metadata")
		}
		if _, exists := seenPackages[item.PackageName]; exists {
			return nil, fmt.Errorf("duplicate extension package %q", item.PackageName)
		}
		seenPackages[item.PackageName] = struct{}{}
		if item.RepositoryIndexURL != "" && item.RepositoryIndexURL != "local:sideload" {
			if _, ok := repositories[item.RepositoryIndexURL]; !ok {
				return nil, fmt.Errorf("extension %q refers to an undeclared repository", item.PackageName)
			}
		}
		if item.BinaryFile == "" {
			if item.BinarySHA256 != "" || item.BinaryType != "" {
				return nil, fmt.Errorf("extension %q has incomplete binary metadata", item.PackageName)
			}
			extensions = append(extensions, MokuArchiveExtension{MokuArchiveExtensionInfo: item})
			continue
		}
		if item.BinaryType != "apk" && item.BinaryType != "jar" && item.BinaryType != "js" {
			return nil, fmt.Errorf("extension %q has an unsupported binary type", item.PackageName)
		}
		expectedPath := "extensions/" + item.PackageName + "." + item.BinaryType
		if item.BinaryFile != expectedPath || !isSHA256(item.BinarySHA256) {
			return nil, fmt.Errorf("extension %q has an invalid binary path or checksum", item.PackageName)
		}
		data, ok := files[item.BinaryFile]
		if !ok || sha256Hex(data) != strings.ToLower(item.BinarySHA256) {
			return nil, fmt.Errorf("extension %q binary is missing or failed SHA-256 verification", item.PackageName)
		}
		declaredFiles[item.BinaryFile] = struct{}{}
		extensions = append(extensions, MokuArchiveExtension{
			MokuArchiveExtensionInfo: item,
			Bytes: data,
		})
	}

	if manifest.Version == MokuArchiveVersion {
		if err := validateMokuArchiveV3Provenance(manifest, backup); err != nil {
			return nil, err
		}
	}

	var settings []byte
	if manifest.SettingsSHA256 != "" {
		var ok bool
		settings, ok = files["settings.json"]
		if !ok || !isSHA256(manifest.SettingsSHA256) || sha256Hex(settings) != strings.ToLower(manifest.SettingsSHA256) || !validMokuSettingsJSON(settings) {
			return nil, fmt.Errorf("settings data is missing, invalid, or failed SHA-256 verification")
		}
		declaredFiles["settings.json"] = struct{}{}
	}
	if manifest.Version >= 2 && settings == nil {
		return nil, fmt.Errorf("portable Moku backup is missing settings.json")
	}
	if len(declaredFiles) != len(files) {
		return nil, fmt.Errorf("archive contains files not declared in the manifest")
	}

	return &MokuArchive{
		Backup: backup,
		BackupBytes: backupBytes,
		Covers: covers,
		Extensions: extensions,
		Settings: settings,
		SourceVariants: append([]MokuArchiveSourceVariantInfo(nil), manifest.SourceVariants...),
		SourceProvenance: append([]MokuArchiveSourceProvenance(nil), manifest.SourceProvenance...),
		Manifest: manifest,
	}, nil
}

func validMokuExtensionPath(name string) bool {
	if !strings.HasPrefix(name, "extensions/") || strings.Contains(name, "\\") {
		return false
	}
	rest := strings.TrimPrefix(name, "extensions/")
	if rest == "" || strings.Contains(rest, "/") || path.Clean(name) != name {
		return false
	}
	ext := strings.ToLower(path.Ext(rest))
	if ext != ".apk" && ext != ".jar" && ext != ".js" {
		return false
	}
	return validMokuPackageName(strings.TrimSuffix(rest, path.Ext(rest)))
}

func validMokuPackageName(value string) bool {
	if value == "" || len(value) > 128 || !isASCIIAlphaNum(value[0]) {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func isASCIIAlphaNum(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}

func validMokuContentType(value string) bool {
	return value == "manga" || value == "novel" || value == "anime"
}

func validRepositoryIndexURL(value string) bool {
	if value == "" || len(value) > 4096 || strings.ContainsAny(value, "\r\n") {
		return false
	}
	return strings.HasPrefix(value, "https://") || strings.HasPrefix(value, "http://")
}

func validMokuSettingsJSON(data []byte) bool {
	if len(data) == 0 || len(data) > maxSettingsBytes || !json.Valid(data) {
		return false
	}
	var value map[string]json.RawMessage
	return json.Unmarshal(data, &value) == nil && value != nil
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


func validRepositoryKey(value string) bool {
	if value == repository.SideloadRepositoryKey {
		return true
	}
	const prefix = "repo:v1:"
	if !strings.HasPrefix(value, prefix) || len(value) != len(prefix)+64 {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(value, prefix))
	return err == nil
}

func validateMokuArchiveV3Provenance(manifest MokuArchiveManifest, backup *mihonpb.Backup) error {
	repositoriesByKey := make(map[string]string, len(manifest.Repositories))
	for _, item := range manifest.Repositories {
		if item.RepositoryKey == repository.SideloadRepositoryKey || !validRepositoryKey(item.RepositoryKey) {
			return fmt.Errorf("repository %q has an invalid repository key", item.IndexURL)
		}
		expected, err := repository.RepositoryIdentityKey(item.IndexURL)
		if err != nil || expected != item.RepositoryKey {
			return fmt.Errorf("repository %q does not match its repository key", item.IndexURL)
		}
		if _, exists := repositoriesByKey[item.RepositoryKey]; exists {
			return fmt.Errorf("duplicate repository key %q", item.RepositoryKey)
		}
		repositoriesByKey[item.RepositoryKey] = item.IndexURL
	}

	for _, item := range manifest.Extensions {
		if item.RepositoryKey == "" && item.RepositoryIndexURL == "" {
			// The extension binary can be retained, but its former repository
			// cannot be demonstrated (for example, a remote extension moved
			// into the Sideloaded namespace after losing its origin snapshot).
			continue
		}
		if item.RepositoryKey == "" || !validRepositoryKey(item.RepositoryKey) {
			return fmt.Errorf("extension %q has an invalid repository key", item.PackageName)
		}
		if item.RepositoryIndexURL == "local:sideload" {
			if item.RepositoryKey != repository.SideloadRepositoryKey {
				return fmt.Errorf("sideload extension %q has a remote repository key", item.PackageName)
			}
			continue
		}
		indexURL, ok := repositoriesByKey[item.RepositoryKey]
		if !ok || indexURL != item.RepositoryIndexURL {
			return fmt.Errorf("extension %q refers to a repository key/URL pair not declared in the manifest", item.PackageName)
		}
	}

	seenVariants := make(map[string]struct{}, len(manifest.SourceVariants))
	for _, item := range manifest.SourceVariants {
		if !validRepositoryKey(item.RepositoryKey) ||
			!validMokuPackageName(item.PackageName) ||
			item.SourceID <= 0 ||
			len(item.Name) > 512 ||
			len(item.Lang) > 64 ||
			len(item.IconURL) > 4096 ||
			len(item.BaseURL) > 4096 ||
			!validMokuContentType(item.ContentType) {
			return fmt.Errorf("source variant %q/%d has invalid metadata or repository identity", item.PackageName, item.SourceID)
		}
		key := item.RepositoryKey + "\x1f" + item.PackageName + "\x1f" + strconv.FormatInt(item.SourceID, 10)
		if _, exists := seenVariants[key]; exists {
			return fmt.Errorf("duplicate source variant identity for %q/%d", item.PackageName, item.SourceID)
		}
		seenVariants[key] = struct{}{}
	}

	backupIdentities := make(map[string]int, len(backup.Manga))
	for _, manga := range backup.Manga {
		if manga != nil && manga.Source > 0 && manga.Url != "" {
			backupIdentities[mokuCoverIdentity(manga.Source, manga.Url)]++
		}
	}
	seenSources := make(map[string]struct{}, len(manifest.SourceProvenance))
	for _, item := range manifest.SourceProvenance {
		if item.SourceID <= 0 || item.URL == "" || len(item.URL) > 4096 ||
			!validMokuPackageName(item.PackageName) ||
			!validRepositoryKey(item.RepositoryKey) ||
			len(item.RepositoryName) > 512 ||
			len(item.ExtensionName) > 512 {
			return fmt.Errorf("source provenance record has invalid metadata")
		}
		identity := mokuCoverIdentity(item.SourceID, item.URL)
		if backupIdentities[identity] != 1 {
			return fmt.Errorf("source provenance sourceId=%d URL=%q does not match exactly one backup entry", item.SourceID, item.URL)
		}
		if _, exists := seenSources[identity]; exists {
			return fmt.Errorf("duplicate source provenance identity sourceId=%d URL=%q", item.SourceID, item.URL)
		}
		seenSources[identity] = struct{}{}
	}
	return nil
}
