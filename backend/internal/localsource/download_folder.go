package localsource

import (
	"path/filepath"
	"strings"
)

// DownloadFolderFromPath returns the folder shown by the reader's "open
// download folder" action. Keep the per-content-type behavior identical to
// the GraphQL Media.downloadFolderPath resolver.
func DownloadFolderFromPath(contentType, localPath string) (string, bool) {
	if strings.TrimSpace(localPath) == "" {
		return "", false
	}

	var folder string
	switch strings.ToLower(strings.TrimSpace(contentType)) {
	case "manga":
		if archivePath, _, ok := ParseZipPagePath(localPath); ok {
			folder = filepath.Dir(archivePath)
		} else {
			folder = filepath.Dir(filepath.Dir(localPath))
		}
	case "novel", "anime":
		folder = filepath.Dir(localPath)
	default:
		return "", false
	}

	if folder == "" {
		return "", false
	}
	return folder, true
}
