package backup

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"strings"
)

// WriteMokuArchive retains the v2 writer for callers and fixtures that need to
// create a legacy archive. New portable exports should use WriteMokuArchiveV3.
func WriteMokuArchive(backupBytes []byte, covers []MokuArchiveCover, repositories []MokuArchiveRepositoryInfo, extensions []MokuArchiveExtension, settings []byte) ([]byte, error) {
	return writeMokuArchive(backupBytes, covers, repositories, extensions, nil, nil, settings, mokuArchiveV2Version)
}

// WriteMokuArchiveV3 writes an archive with explicit repository provenance for
// installed extensions, source variants and library sources.
func WriteMokuArchiveV3(backupBytes []byte, covers []MokuArchiveCover, repositories []MokuArchiveRepositoryInfo, extensions []MokuArchiveExtension, variants []MokuArchiveSourceVariantInfo, sources []MokuArchiveSourceProvenance, settings []byte) ([]byte, error) {
	return writeMokuArchive(backupBytes, covers, repositories, extensions, variants, sources, settings, MokuArchiveVersion)
}

func writeMokuArchive(backupBytes []byte, covers []MokuArchiveCover, repositories []MokuArchiveRepositoryInfo, extensions []MokuArchiveExtension, variants []MokuArchiveSourceVariantInfo, sources []MokuArchiveSourceProvenance, settings []byte, version int) ([]byte, error) {
	if len(backupBytes) == 0 || len(backupBytes) > maxBackupBytes {
		return nil, fmt.Errorf("library backup has an invalid size")
	}
	if _, err := ReadMihonBytes(backupBytes); err != nil {
		return nil, fmt.Errorf("invalid library backup: %w", err)
	}
	if !validMokuSettingsJSON(settings) {
		return nil, fmt.Errorf("settings payload must be a non-empty JSON object")
	}
	if len(covers) > maxCoverCount || len(repositories) > maxRepositoryCount || len(extensions) > maxExtensionCount ||
		len(variants) > maxSourceVariantCount || len(sources) > maxSourceProvenanceCount {
		return nil, fmt.Errorf("portable backup contains too many items")
	}

	manifest := MokuArchiveManifest{
		Format: MokuArchiveFormat,
		Version: version,
		BackupSHA256: sha256Hex(backupBytes),
		Repositories: append([]MokuArchiveRepositoryInfo(nil), repositories...),
		SourceVariants: append([]MokuArchiveSourceVariantInfo(nil), variants...),
		SourceProvenance: append([]MokuArchiveSourceProvenance(nil), sources...),
	}
	files := make(map[string][]byte, 2+len(covers)+len(extensions))
	files["backup.tachibk"] = backupBytes
	files["settings.json"] = settings
	manifest.SettingsSHA256 = sha256Hex(settings)

	for i, cover := range covers {
		ext := strings.ToLower(cover.Ext)
		if !strings.HasPrefix(ext, ".") || !validMokuCoverPath("covers/cover"+ext) || !validCoverImage(cover.Bytes, ext) {
			return nil, fmt.Errorf("cover %d is not a supported image", i)
		}
		if cover.SourceID <= 0 || cover.URL == "" || len(cover.URL) > 4096 || len(cover.Bytes) > maxCoverBytes {
			return nil, fmt.Errorf("cover %d has invalid identity or size", i)
		}
		file := fmt.Sprintf("covers/cover-%04d%s", i+1, ext)
		files[file] = cover.Bytes
		manifest.Covers = append(manifest.Covers, MokuArchiveCoverInfo{
			SourceID: cover.SourceID,
			URL: cover.URL,
			Title: cover.Title,
			File: file,
			SHA256: sha256Hex(cover.Bytes),
		})
	}

	for _, repository := range manifest.Repositories {
		if !validRepositoryIndexURL(repository.IndexURL) || !validMokuContentType(repository.ContentType) {
			return nil, fmt.Errorf("repository %q has invalid metadata", repository.IndexURL)
		}
	}

	seenPackages := make(map[string]struct{}, len(extensions))
	for _, extension := range extensions {
		info := extension.MokuArchiveExtensionInfo
		if !validMokuPackageName(info.PackageName) || !validMokuContentType(info.ContentType) || len(info.Name) > 512 {
			return nil, fmt.Errorf("extension %q has invalid metadata", info.PackageName)
		}
		if info.Name == "" {
			info.Name = info.PackageName
		}
		if _, exists := seenPackages[info.PackageName]; exists {
			return nil, fmt.Errorf("duplicate extension package %q", info.PackageName)
		}
		seenPackages[info.PackageName] = struct{}{}
		if info.RepositoryIndexURL != "" && info.RepositoryIndexURL != "local:sideload" {
			found := false
			for _, repository := range manifest.Repositories {
				if repository.IndexURL == info.RepositoryIndexURL {
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("extension %q refers to an undeclared repository", info.PackageName)
			}
		}
		if len(extension.Bytes) > 0 {
			if info.BinaryType != "apk" && info.BinaryType != "jar" && info.BinaryType != "js" {
				return nil, fmt.Errorf("extension %q has unsupported binary type", info.PackageName)
			}
			file := "extensions/" + info.PackageName + "." + info.BinaryType
			if !validMokuExtensionPath(file) || len(extension.Bytes) > maxExtensionBytes {
				return nil, fmt.Errorf("extension %q binary has invalid path or size", info.PackageName)
			}
			if _, exists := files[file]; exists {
				return nil, fmt.Errorf("duplicate archive path %q", file)
			}
			files[file] = extension.Bytes
			info.BinaryFile = file
			info.BinarySHA256 = sha256Hex(extension.Bytes)
		} else {
			info.BinaryFile = ""
			info.BinarySHA256 = ""
			info.BinaryType = ""
		}
		manifest.Extensions = append(manifest.Extensions, info)
	}

	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return nil, fmt.Errorf("encode portable backup manifest: %w", err)
	}
	if len(manifestBytes) > maxManifestBytes {
		return nil, fmt.Errorf("portable backup manifest is too large")
	}
	files["manifest.json"] = manifestBytes

	var output bytes.Buffer
	zw := zip.NewWriter(&output)
	add := func(name string, data []byte) error {
		if path.Clean(name) != name || strings.HasPrefix(name, "../") {
			return fmt.Errorf("unsafe archive path %q", name)
		}
		entry, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = entry.Write(data)
		return err
	}
	for _, name := range []string{"backup.tachibk", "settings.json"} {
		if err := add(name, files[name]); err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("write archive file %q: %w", name, err)
		}
	}
	for _, cover := range manifest.Covers {
		if err := add(cover.File, files[cover.File]); err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("write archive cover %q: %w", cover.File, err)
		}
	}
	for _, extension := range manifest.Extensions {
		if extension.BinaryFile == "" {
			continue
		}
		if err := add(extension.BinaryFile, files[extension.BinaryFile]); err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("write archive extension %q: %w", extension.PackageName, err)
		}
	}
	if err := add("manifest.json", manifestBytes); err != nil {
		_ = zw.Close()
		return nil, fmt.Errorf("write archive manifest: %w", err)
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("finish portable backup: %w", err)
	}
	if output.Len() > maxMokuArchiveBytes {
		return nil, fmt.Errorf("portable backup exceeds the archive size limit")
	}
	raw := output.Bytes()
	if _, err := ReadMokuArchive(raw); err != nil {
		return nil, fmt.Errorf("portable backup failed its own validation: %w", err)
	}
	return raw, nil
}
