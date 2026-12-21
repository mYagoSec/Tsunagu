package rest

import (
	"bytes"
	"errors"
	"log"
	"strings"
	"testing"
	"time"
)

func captureCoverCandidateLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &output
}

func TestLogCoverCandidatePerfIdentifiesSourceWithoutLeakingURL(t *testing.T) {
	output := captureCoverCandidateLog(t)
	candidate := coverCandidate{
		kind: "media.cover_path",
		url:  "https://user:password@127.0.0.1/media/private-cover.jpg?token=secret",
	}

	logCoverCandidatePerf(42, candidate, 125*time.Millisecond, errors.New("connection refused"))
	message := output.String()
	for _, expected := range []string{
		"cover_candidate_perf",
		"media_id=42",
		"candidate=media.cover_path",
		"scheme=https",
		"host=127.0.0.1",
		"duration_ms=125",
		"status=error",
	} {
		if !strings.Contains(message, expected) {
			t.Fatalf("expected log to contain %q, got %q", expected, message)
		}
	}
	for _, private := range []string{
		"user:password",
		"/media/private-cover.jpg",
		"token=secret",
	} {
		if strings.Contains(message, private) {
			t.Fatalf("cover candidate log leaked %q: %q", private, message)
		}
	}
}

func TestLogCoverCandidatePerfOmitsFastSuccessfulCandidates(t *testing.T) {
	output := captureCoverCandidateLog(t)
	logCoverCandidatePerf(42, coverCandidate{kind: "metadata.cover_url", url: "https://covers.example/image.jpg"}, time.Millisecond, nil)
	if output.Len() != 0 {
		t.Fatalf("fast successful candidate should not log, got %q", output.String())
	}
}
