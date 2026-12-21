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
	profile.logSlow()

	message := output.String()
	if !strings.Contains(message, "operation=OrphanedDownloads") {
		t.Fatalf("expected actual operation in profile log, got %q", message)
	}
	if strings.Contains(message, "operation=Library") {
		t.Fatalf("OrphanedDownloads must not be mislabeled as Library: %q", message)
	}
}
