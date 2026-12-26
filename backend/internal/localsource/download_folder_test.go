package localsource

import (
	"path/filepath"
	"testing"
)

func TestDownloadFolderFromPath(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		localPath   string
		want        string
		wantOK      bool
	}{
		{
			name:        "manga page",
			contentType: "manga",
			localPath:   filepath.Join("library", "manga", "Title", "Chapter 1", "001.jpg"),
			want:        filepath.Join("library", "manga", "Title"),
			wantOK:      true,
		},
		{
			name:        "manga archive page",
			contentType: "manga",
			localPath:   ZipPagePath(filepath.Join("library", "manga", "Title", "Chapter 1.cbz"), "001.jpg"),
			want:        filepath.Join("library", "manga", "Title"),
			wantOK:      true,
		},
		{
			name:        "novel chapter",
			contentType: "novel",
			localPath:   filepath.Join("library", "novels", "Title", "chapter.epub"),
			want:        filepath.Join("library", "novels", "Title"),
			wantOK:      true,
		},
		{
			name:        "anime episode",
			contentType: "anime",
			localPath:   filepath.Join("library", "anime", "Title", "episode.mp4"),
			want:        filepath.Join("library", "anime", "Title"),
			wantOK:      true,
		},
		{
			name:        "unknown content type",
			contentType: "comics",
			localPath:   filepath.Join("library", "comics", "Title", "page.jpg"),
			wantOK:      false,
		},
		{
			name:        "empty path",
			contentType: "manga",
			localPath:   "",
			wantOK:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := DownloadFolderFromPath(tt.contentType, tt.localPath)
			if ok != tt.wantOK {
				t.Fatalf("DownloadFolderFromPath() ok = %t, want %t (folder %q)", ok, tt.wantOK, got)
			}
			if got != tt.want {
				t.Fatalf("DownloadFolderFromPath() = %q, want %q", got, tt.want)
			}
		})
	}
}
