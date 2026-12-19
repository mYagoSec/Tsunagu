package graph

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"tsunagu/backend/internal/api/graph/model"
)

func TestStorageInfoCacheCoalescesConcurrentRefresh(t *testing.T) {
	r := &Resolver{}
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	compute := func() (*model.StorageInfo, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return &model.StorageInfo{}, nil
	}

	const readers = 24
	results := make([]*model.StorageInfo, readers)
	errs := make([]error, readers)
	var wg sync.WaitGroup
	wg.Add(readers)
	for i := range readers {
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = r.cachedStorageInfo(compute)
		}(i)
	}
	<-started
	close(release)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("refresh compute called %d times, want one shared refresh", got)
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("reader %d: %v", i, err)
		}
		if results[i] != results[0] {
			t.Fatalf("reader %d received a different cached snapshot", i)
		}
	}
}

func TestStorageInfoCacheInvalidationWaitsForInFlightRefresh(t *testing.T) {
	r := &Resolver{}
	started := make(chan struct{})
	release := make(chan struct{})
	first := &model.StorageInfo{}
	go func() {
		_, _ = r.cachedStorageInfo(func() (*model.StorageInfo, error) {
			close(started)
			<-release
			return first, nil
		})
	}()
	<-started

	invalidated := make(chan struct{})
	go func() {
		r.invalidateStorageInfoCache()
		close(invalidated)
	}()
	close(release)
	<-invalidated

	r.storageInfoMu.Lock()
	cached := r.storageInfoCache
	r.storageInfoMu.Unlock()
	if cached != nil {
		t.Fatal("an in-flight refresh repopulated the cache after invalidation")
	}

	second := &model.StorageInfo{}
	got, err := r.cachedStorageInfo(func() (*model.StorageInfo, error) {
		return second, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != second {
		t.Fatal("the next request did not compute a fresh snapshot")
	}
}

func TestStorageInfoCacheDoesNotCacheErrors(t *testing.T) {
	r := &Resolver{}
	wantErr := errors.New("temporary storage scan failure")
	if _, err := r.cachedStorageInfo(func() (*model.StorageInfo, error) {
		return nil, wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("first refresh error = %v, want %v", err, wantErr)
	}

	fresh := &model.StorageInfo{}
	got, err := r.cachedStorageInfo(func() (*model.StorageInfo, error) {
		return fresh, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != fresh {
		t.Fatal("failed refresh was unexpectedly cached")
	}
}
