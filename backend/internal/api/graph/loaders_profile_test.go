package graph

import "testing"

func TestShouldProfileGraphQLLoaderOperation(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{name: "Library", want: true},
		{name: "OrphanedDownloads", want: true},
		{name: "Media", want: true},
		{name: "Chapters", want: true},
		{name: "SyncChapters", want: true},
		{name: "Search", want: false},
		{name: "PopularManga", want: false},
		{name: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldProfileGraphQLLoaderOperation(tt.name); got != tt.want {
				t.Fatalf("shouldProfileGraphQLLoaderOperation(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}
