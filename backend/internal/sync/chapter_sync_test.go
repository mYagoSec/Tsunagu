package sync

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/singleflight"

	"tsunagu/backend/internal/db/sqlcgen"
)

func waitChapterSyncResult(t *testing.T, resultCh <-chan singleflight.Result) singleflight.Result {
	t.Helper()
	select {
	case result := <-resultCh:
		return result
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for chapter sync")
		return singleflight.Result{}
	}
}

func waitForChapterSyncStart(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("chapter sync did not start")
	}
}

func TestBeginChapterSyncCoalescesConcurrentRequestsForSameMedia(t *testing.T) {
	s := &Syncer{}
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	first := s.beginChapterSync(42, func() ([]sqlcgen.Chapter, error) {
		calls.Add(1)
		close(started)
		<-release
		return []sqlcgen.Chapter{{ID: 7}}, nil
	})
	waitForChapterSyncStart(t, started)

	second := s.beginChapterSync(42, func() ([]sqlcgen.Chapter, error) {
		calls.Add(1)
		return []sqlcgen.Chapter{{ID: 8}}, nil
	})
	close(release)

	firstResult := waitChapterSyncResult(t, first)
	secondResult := waitChapterSyncResult(t, second)
	if firstResult.Err != nil || secondResult.Err != nil {
		t.Fatalf("shared chapter sync failed: first=%v second=%v", firstResult.Err, secondResult.Err)
	}
	if calls.Load() != 1 {
		t.Fatalf("ran %d source syncs for one media; want exactly one", calls.Load())
	}

	for name, result := range map[string]singleflight.Result{"first": firstResult, "second": secondResult} {
		chapters, ok := result.Val.([]sqlcgen.Chapter)
		if !ok || len(chapters) != 1 || chapters[0].ID != 7 {
			t.Errorf("%s caller received unexpected chapters: %#v", name, result.Val)
		}
	}
}

func TestBeginChapterSyncKeepsDifferentMediaIndependent(t *testing.T) {
	s := &Syncer{}
	var calls atomic.Int32
	startedOne := make(chan struct{})
	startedTwo := make(chan struct{})
	release := make(chan struct{})

	first := s.beginChapterSync(101, func() ([]sqlcgen.Chapter, error) {
		calls.Add(1)
		close(startedOne)
		<-release
		return []sqlcgen.Chapter{{ID: 1}}, nil
	})
	second := s.beginChapterSync(202, func() ([]sqlcgen.Chapter, error) {
		calls.Add(1)
		close(startedTwo)
		<-release
		return []sqlcgen.Chapter{{ID: 2}}, nil
	})

	waitForChapterSyncStart(t, startedOne)
	waitForChapterSyncStart(t, startedTwo)
	close(release)

	if firstResult, secondResult := waitChapterSyncResult(t, first), waitChapterSyncResult(t, second); firstResult.Err != nil || secondResult.Err != nil {
		t.Fatalf("independent chapter sync failed: first=%v second=%v", firstResult.Err, secondResult.Err)
	}
	if calls.Load() != 2 {
		t.Fatalf("ran %d source syncs for two different media; want two", calls.Load())
	}
}

func TestBeginChapterSyncSharesSourceErrors(t *testing.T) {
	s := &Syncer{}
	expected := errors.New("source chapter fetch failed")
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	first := s.beginChapterSync(303, func() ([]sqlcgen.Chapter, error) {
		calls.Add(1)
		close(started)
		<-release
		return nil, expected
	})
	waitForChapterSyncStart(t, started)
	second := s.beginChapterSync(303, func() ([]sqlcgen.Chapter, error) {
		calls.Add(1)
		return nil, nil
	})
	close(release)

	firstResult := waitChapterSyncResult(t, first)
	secondResult := waitChapterSyncResult(t, second)
	if !errors.Is(firstResult.Err, expected) || !errors.Is(secondResult.Err, expected) {
		t.Fatalf("shared error not propagated: first=%v second=%v", firstResult.Err, secondResult.Err)
	}
	if calls.Load() != 1 {
		t.Fatalf("ran %d source syncs after a shared failure; want exactly one", calls.Load())
	}
}
