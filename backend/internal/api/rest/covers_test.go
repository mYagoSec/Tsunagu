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


func TestPublicCoverCandidatesRejectsLocalAndPrivateTargets(t *testing.T) {
	input := []coverCandidate{
		{kind: "loopback", url: "https://127.0.0.1/media/cover.jpg"},
		{kind: "localhost", url: "http://localhost:6007/media/cover.jpg"},
		{kind: "private", url: "http://192.168.1.10/cover.jpg"},
		{kind: "unsupported", url: "ftp://cdn.example/cover.jpg"},
		{kind: "public", url: "https://cdn.example/cover.jpg"},
	}
	got := publicCoverCandidates(input)
	if len(got) != 1 {
		t.Fatalf("got %d public candidates, want 1: %+v", len(got), got)
	}
	if got[0].kind != "public" || got[0].url != "https://cdn.example/cover.jpg" {
		t.Fatalf("unexpected public candidate: %+v", got[0])
	}
}

func TestPublicCoverCandidatesNormalizesSchemeRelativeAndSchemeLessURLs(t *testing.T) {
	got := publicCoverCandidates([]coverCandidate{
		{kind: "scheme-relative", url: "//cdn.example/cover.jpg"},
		{kind: "scheme-less", url: "cdn.example/cover.jpg"},
	})
	if len(got) != 2 {
		t.Fatalf("got %d candidates, want 2: %+v", len(got), got)
	}
	for _, candidate := range got {
		if !strings.HasPrefix(candidate.url, "https://") {
			t.Errorf("candidate URL was not normalized: %+v", candidate)
		}
	}
}


func TestLogCoverSourcePerfIdentifiesOriginWithoutLeakingURL(t *testing.T) {
	output := captureCoverCandidateLog(t)
	started := time.Now().Add(-125 * time.Millisecond)
	logCoverSourcePerf(42, "cover_override", "downloaded_direct", started)
	message := output.String()
	for _, expected := range []string{
		"cover_source_perf",
		"media_id=42",
		"source=cover_override",
		"status=downloaded_direct",
		"duration_ms=",
	} {
		if !strings.Contains(message, expected) {
			t.Fatalf("expected log to contain %q, got %q", expected, message)
		}
	}
	for _, private := range []string{"https://", "cover title", "token="} {
		if strings.Contains(message, private) {
			t.Fatalf("cover source log leaked %q: %q", private, message)
		}
	}
}
