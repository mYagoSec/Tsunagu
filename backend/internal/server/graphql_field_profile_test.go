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

	for _, tc := range []struct {
		operation string
		field     string
	}{
		{operation: "OrphanedDownloads", field: "Query.orphanedDownloads"},
		{operation: "Media", field: "Query.media"},
	} {
		profile := &graphFieldProfile{fields: make(map[string]*graphFieldTiming)}
		profile.record(tc.operation, tc.field, 300*time.Millisecond, nil)
		profile.logSlow()
	}

	message := output.String()
	for _, tc := range []struct {
		operation string
		field     string
	}{
		{operation: "OrphanedDownloads", field: "Query.orphanedDownloads"},
		{operation: "Media", field: "Query.media"},
	} {
		if !strings.Contains(message, "operation="+tc.operation+" field="+tc.field) {
			t.Fatalf("expected actual operation/field %s/%s in profile log, got %q", tc.operation, tc.field, message)
		}
		if strings.Contains(message, "operation=Library field="+tc.field) {
			t.Fatalf("%s must not be mislabeled as Library: %q", tc.operation, message)
		}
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
		{name: "SyncChapters", want: true},
		{name: "Chapters", want: true},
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
