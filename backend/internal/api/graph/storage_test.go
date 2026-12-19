package graph

import (
	"errors"
	"fmt"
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


func TestStorageDiskStatsUsesDownloadsVolume(t *testing.T) {
	volumes := map[string]struct {
		total int64
		free  int64
	}{
		"media-volume":      {total: 1000, free: 700},
		"downloads-volume": {total: 2000, free: 125},
	}
	var calls []string
	stats := func(path string) (int64, int64, error) {
		calls = append(calls, path)
		volume, ok := volumes[path]
		if !ok {
			return 0, 0, fmt.Errorf("unexpected path %q", path)
		}
		return volume.total, volume.free, nil
	}

	total, mediaFree, downloadsFree, err := storageDiskStats("media-volume", "downloads-volume", stats)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1000 || mediaFree != 700 || downloadsFree != 125 {
		t.Fatalf("storageDiskStats() = (%d, %d, %d), want (1000, 700, 125)", total, mediaFree, downloadsFree)
	}
	if len(calls) != 2 || calls[0] != "media-volume" || calls[1] != "downloads-volume" {
		t.Fatalf("disk stats paths = %v, want media then downloads volume", calls)
	}
}

func TestStorageDiskStatsReusesMediaVolumeWhenPathsMatch(t *testing.T) {
	calls := 0
	stats := func(path string) (int64, int64, error) {
		calls++
		return 1000, 700, nil
	}

	total, mediaFree, downloadsFree, err := storageDiskStats("same-volume", "same-volume", stats)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1000 || mediaFree != 700 || downloadsFree != 700 {
		t.Fatalf("storageDiskStats() = (%d, %d, %d), want (1000, 700, 700)", total, mediaFree, downloadsFree)
	}
	if calls != 1 {
		t.Fatalf("disk stats called %d times, want one call for a shared path", calls)
	}
}

func TestStorageDiskStatsReturnsDownloadsVolumeError(t *testing.T) {
	wantErr := errors.New("downloads volume unavailable")
	stats := func(path string) (int64, int64, error) {
		if path == "downloads-volume" {
			return 0, 0, wantErr
		}
		return 1000, 700, nil
	}

	_, _, _, err := storageDiskStats("media-volume", "downloads-volume", stats)
	if !errors.Is(err, wantErr) {
		t.Fatalf("storageDiskStats() error = %v, want wrapped %v", err, wantErr)
	}
}
