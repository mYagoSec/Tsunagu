package server

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"
)

func TestGraphFieldProfileLogsActualOperationName(t *testing.T) {
	previous := log.Writer()
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })

	profile := &graphFieldProfile{fields: make(map[string]*graphFieldTiming)}
	profile.record("OrphanedDownloads", "Query.orphanedDownloads", 300*time.Millisecond, nil)
	profile.record("Media", "Query.media", 300*time.Millisecond, nil)
	profile.logSlow()

	message := output.String()
	for _, operation := range []string{"OrphanedDownloads", "Media"} {
		if !strings.Contains(message, "operation="+operation) {
			t.Fatalf("expected actual operation %s in profile log, got %q", operation, message)
		}
	}
	if strings.Contains(message, "operation=Library field=Query.orphanedDownloads") {
		t.Fatalf("OrphanedDownloads must not be mislabeled as Library: %q", message)
	}
	if strings.Contains(message, "operation=Library field=Query.media") {
		t.Fatalf("Media must not be mislabeled as Library: %q", message)
	}
}

func TestShouldProfileGraphQLOperation(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{name: "Library", want: true},
		{name: "OrphanedDownloads", want: true},
		{name: "Media", want: true},
		{name: "Search", want: false},
		{name: "PopularManga", want: false},
		{name: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldProfileGraphQLOperation(tt.name); got != tt.want {
				t.Fatalf("shouldProfileGraphQLOperation(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}
