package repository

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

func bytesField(b []byte, num protowire.Number, v []byte) []byte {
	b = protowire.AppendTag(b, num, protowire.BytesType)
	return protowire.AppendBytes(b, v)
}

// novelIndexPB is a one-extension index_v2 shaped like Example Novels's.
func novelIndexPB() []byte {
	var res []byte
	res = bytesField(res, 501, []byte("https://example.com/novel.jar"))
	var src []byte
	src = bytesField(src, 3, []byte("en"))
	var ext []byte
	ext = bytesField(ext, 1, []byte("Example Novel"))
	ext = bytesField(ext, 2, []byte("eu.kanade.tachiyomi.novelextension.en.example"))
	ext = bytesField(ext, 3, res)
	ext = bytesField(ext, 6, []byte("1.6.12"))
	ext = bytesField(ext, 8, src)
	list := bytesField(nil, 1, ext)
	idx := bytesField(nil, 1, []byte("Example Novels"))
	return bytesField(idx, 101, list)
}

const decoyIndex = `[{"name":"Outdated App","pkg":"eu.kanade.tachiyomi.extension.all.outdated","apk":"x.apk","lang":"all","version":"1.4.1"}]`

func TestFetchIndexFollowsIndexV2(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/repo/index.min.json", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(decoyIndex)) })
	mux.HandleFunc("/repo/repo.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"index_v2":"` + srv.URL + `/repo/index.pb","meta":{"name":"Example Novels"}}`))
	})
	mux.HandleFunc("/repo/index.pb", func(w http.ResponseWriter, _ *http.Request) { w.Write(novelIndexPB()) })
	mux.HandleFunc("/plain/index.min.json", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(decoyIndex)) })

	for _, u := range []string{srv.URL + "/repo/index.min.json", srv.URL + "/repo/repo.json"} {
		exts, err := FetchIndex(u)
		if err != nil {
			t.Fatalf("%s: %v", u, err)
		}
		if len(exts) != 1 || exts[0].Name != "Example Novel" || exts[0].JarURL != "https://example.com/novel.jar" || exts[0].Lang != "en" {
			t.Fatalf("%s: got %+v, want the Example Novel entry from index_v2", u, exts)
		}
	}

	// No repo.json: the index is used as given.
	exts, err := FetchIndex(srv.URL + "/plain/index.min.json")
	if err != nil || len(exts) != 1 || exts[0].Name != "Outdated App" {
		t.Fatalf("plain index: %+v %v", exts, err)
	}
}

func TestIndexV2URLReportsDiscoveryFailures(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	mux.HandleFunc("/http/repo.json", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
	})
	mux.HandleFunc("/invalid/repo.json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{"))
	})
	mux.HandleFunc("/missing/repo.json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"meta":{"name":"Legacy repository"}}`))
	})

	cases := []struct {
		name string
		path string
		want string
	}{
		{name: "http status", path: "http", want: "HTTP 503"},
		{name: "invalid JSON", path: "invalid", want: "decode"},
		{name: "missing index_v2", path: "missing", want: "does not declare"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := indexV2URL(context.Background(), srv.URL+"/"+tc.path+"/index.json")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("indexV2URL() = %q, %v; want an error containing %q", got, err, tc.want)
			}
		})
	}
}

func TestFetchIndexFallsBackWhenIndexV2DiscoveryFails(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/repo/repo.json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("not-json"))
	})
	mux.HandleFunc("/repo/index.json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"name":"Tachiyomi: Example","pkg":"eu.kanade.tachiyomi.extension.all.example","apk":"x.apk","lang":"all","version":"1.4.1"}]`))
	})

	exts, err := FetchIndex(srv.URL + "/repo/index.json")
	if err != nil || len(exts) != 1 || exts[0].PackageName != "eu.kanade.tachiyomi.extension.all.example" {
		t.Fatalf("got %+v %v", exts, err)
	}
}

func TestClassifyContentType(t *testing.T) {
	for pkg, want := range map[string]string{
		"eu.kanade.tachiyomi.extension.en.example":      "manga",
		"eu.kanade.tachiyomi.animeextension.en.example": "anime",
		"eu.kanade.tachiyomi.novelextension.en.example": "novel",
	} {
		if got := ClassifyContentType(pkg); got != want {
			t.Errorf("ClassifyContentType(%q) = %q, want %q", pkg, got, want)
		}
	}
}

// aniyomiIndexPB is shaped like Secozzi's: field 8 is a varint flag and the
// sources sit in field 9.
func aniyomiIndexPB() []byte {
	res := bytesField(nil, 1, []byte("https://example.com/anime.apk"))
	src := bytesField(nil, 3, []byte("all"))
	var ext []byte
	ext = bytesField(ext, 1, []byte("Example Anime"))
	ext = bytesField(ext, 2, []byte("eu.kanade.tachiyomi.animeextension.all.example"))
	ext = bytesField(ext, 3, res)
	ext = bytesField(ext, 6, []byte("17.2"))
	ext = protowire.AppendTag(ext, 8, protowire.VarintType)
	ext = protowire.AppendVarint(ext, 1)
	ext = bytesField(ext, 9, src)
	idx := bytesField(nil, 1, []byte("Example Anime Repo"))
	return bytesField(idx, 101, bytesField(nil, 1, ext))
}

func TestFetchIndexAniyomiLayout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(aniyomiIndexPB()) }))
	defer srv.Close()
	exts, err := FetchIndex(srv.URL + "/index.pb")
	if err != nil {
		t.Fatal(err)
	}
	if len(exts) != 1 || exts[0].PackageName != "eu.kanade.tachiyomi.animeextension.all.example" || exts[0].Lang != "all" {
		t.Fatalf("got %+v", exts)
	}
}

func TestFetchIndexFallsBackWhenIndexV2IsDead(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/repo/repo.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"index_v2":"` + srv.URL + `/moved/index.pb"}`))
	})
	mux.HandleFunc("/repo/index.min.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`[{"name":"Tachiyomi: Example","pkg":"eu.kanade.tachiyomi.extension.all.example","apk":"x.apk","lang":"all","version":"1.4.1"}]`))
	})
	exts, err := FetchIndex(srv.URL + "/repo/index.min.json")
	if err != nil || len(exts) != 1 || exts[0].PackageName != "eu.kanade.tachiyomi.extension.all.example" {
		t.Fatalf("got %+v %v", exts, err)
	}
}

// A repo's version string must not steer the download outside the cache.
func TestDownloadExtensionFileStaysInCache(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("jar"))
	}))
	defer srv.Close()
	cache := filepath.Join(t.TempDir(), "cache")
	path, err := DownloadExtensionFile(cache, "eu.kanade.tachiyomi.extension.en.x", "1/../../../escaped", srv.URL, "jar")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(path) != cache {
		t.Fatalf("downloaded to %s, outside %s", path, cache)
	}
}


func TestDownloadExtensionFileContextRejectsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := DownloadExtensionFileContext(ctx, t.TempDir(), "eu.kanade.tachiyomi.extension.en.x", "1", "http://127.0.0.1/file.jar", "jar"); !errors.Is(err, context.Canceled) {
		t.Fatalf("DownloadExtensionFileContext with canceled context returned %v, want context.Canceled", err)
	}
}

func TestDownloadExtensionFileContextCancelsInFlightRequest(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cacheDir := t.TempDir()
	done := make(chan error, 1)
	go func() {
		_, err := DownloadExtensionFileContext(ctx, cacheDir, "eu.kanade.tachiyomi.extension.en.x", "1", srv.URL+"/file.jar", "jar")
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("download request did not start")
	}
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("download returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("download did not stop after context cancellation")
	}
}

func TestFetchIndexContextRejectsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := FetchIndexContext(ctx, "http://127.0.0.1/index.pb"); err != context.Canceled {
		t.Fatalf("FetchIndexContext with canceled context returned %v, want context.Canceled", err)
	}
}

func TestNovelToParsedExtensionsNormalizesPortugueseLanguage(t *testing.T) {
	parsed := novelToParsedExtensions([]novelRepoEntry{
		{
			ID:      "blogdoamonnovels",
			Name:    "Blog do Amon Novels",
			Lang:    "Português",
			Version: "1.0.2",
			URL:     "https://example.com/blogdoamon.js",
		},
		{
			ID:      "novel-en",
			Name:    "Example English Novels",
			Lang:    "English",
			Version: "1.0.0",
			URL:     "https://example.com/english.js",
		},
	})

	if len(parsed) != 2 {
		t.Fatalf("got %d parsed extensions, want 2", len(parsed))
	}
	if parsed[0].Lang != "pt-br" {
		t.Errorf("Portuguese novel language = %q, want pt-br", parsed[0].Lang)
	}
	if parsed[1].Lang != "en" {
		t.Errorf("English novel language = %q, want en", parsed[1].Lang)
	}
	if parsed[0].ContentType != "novel" || parsed[0].JarURL == "" {
		t.Errorf("Portuguese plugin metadata was not preserved: %+v", parsed[0])
	}
}


func TestDownloadExtensionFileUsesDistinctLocalArtifactKeys(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("jar"))
	}))
	defer srv.Close()

	cache := t.TempDir()
	first, err := DownloadExtensionFile(cache, "ext-42", "1.0", srv.URL, "jar")
	if err != nil {
		t.Fatal(err)
	}
	second, err := DownloadExtensionFile(cache, "ext-91", "1.0", srv.URL, "jar")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("two local extension rows shared one artifact path: %q", first)
	}
	if filepath.Base(first) != "ext-42-1.0.jar" || filepath.Base(second) != "ext-91-1.0.jar" {
		t.Fatalf("unexpected artifact paths: %q, %q", first, second)
	}
}
