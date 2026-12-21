package server

import (
	"bytes"
	"database/sql"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/vektah/gqlparser/v2/gqlerror"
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
		profile.logSlowOrFailed()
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
		{name: "About", want: true},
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

func TestGraphQLOperationPerfLogsSlowOperationName(t *testing.T) {
	previous := log.Writer()
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })

	logGraphQLOperationPerf("Library", time.Now().Add(-time.Second), &graphql.Response{}, sql.DBStats{}, sql.DBStats{})

	message := output.String()
	if !strings.Contains(message, "graphql_operation_perf operation=Library") ||
		!strings.Contains(message, "status=success") {
		t.Fatalf("expected a slow Library operation summary, got %q", message)
	}
}

func TestGraphQLOperationPerfLogsGraphQLErrors(t *testing.T) {
	previous := log.Writer()
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })

	response := &graphql.Response{Errors: gqlerror.List{{Message: "resolver failed"}}}
	logGraphQLOperationPerf("OrphanedDownloads", time.Now(), response, sql.DBStats{}, sql.DBStats{})

	message := output.String()
	if !strings.Contains(message, "operation=OrphanedDownloads") ||
		!strings.Contains(message, "status=error errors=1") {
		t.Fatalf("expected a GraphQL error summary, got %q", message)
	}
}

func TestGraphQLOperationPerfSkipsFastSuccessfulOperation(t *testing.T) {
	previous := log.Writer()
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })

	logGraphQLOperationPerf("Media", time.Now(), &graphql.Response{}, sql.DBStats{}, sql.DBStats{})

	if output.Len() != 0 {
		t.Fatalf("fast successful operations should not create log noise, got %q", output.String())
	}
}

func TestGraphFieldProfileLogsFastFailures(t *testing.T) {
	previous := log.Writer()
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })

	profile := &graphFieldProfile{fields: make(map[string]*graphFieldTiming)}
	profile.record("About", "Query.about", 15*time.Millisecond, errors.New("setting read failed"))
	profile.logSlowOrFailed()

	message := output.String()
	if !strings.Contains(message, "operation=About field=Query.about") ||
		!strings.Contains(message, "failures=1") {
		t.Fatalf("expected a fast failed About field in the profile log, got %q", message)
	}
	if strings.Contains(message, "setting read failed") {
		t.Fatalf("profile logs must not expose resolver error details, got %q", message)
	}
}
