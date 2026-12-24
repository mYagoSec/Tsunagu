package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	sandboxv1 "tsunagu/backend/internal/sandbox/gen/sandbox/v1"
)

type bigImageServer struct {
	sandboxv1.UnimplementedExtensionServiceServer
	size int
}

func (s *bigImageServer) GetImageBytes(context.Context, *sandboxv1.ImageRequest) (*sandboxv1.ImageData, error) {
	return &sandboxv1.ImageData{Data: make([]byte, s.size), ContentType: "image/jpeg"}, nil
}

// Long-strip pages are often well over gRPC's 4MB default message size.
func TestGetImageBytesAcceptsLargeImages(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	sandboxv1.RegisterExtensionServiceServer(srv, &bigImageServer{size: 24 << 20})
	go srv.Serve(lis)
	defer srv.Stop()

	c, err := NewClient(lis.Addr().String(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	img, err := c.GetImageBytes(context.Background(), "ext", "https://example.com/page.jpg")
	if err != nil {
		t.Fatalf("24MB image: %v", err)
	}
	if len(img.Data) != 24<<20 {
		t.Fatalf("got %d bytes, want %d", len(img.Data), 24<<20)
	}
}

type tokenServer struct {
	sandboxv1.UnimplementedExtensionServiceServer
	got chan []string
}

func (s *tokenServer) ListLoadedExtensions(ctx context.Context, _ *sandboxv1.Empty) (*sandboxv1.ExtensionList, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	s.got <- md.Get("authorization")
	return &sandboxv1.ExtensionList{}, nil
}

func TestExternalSandboxGetsToken(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ts := &tokenServer{got: make(chan []string, 4)}
	srv := grpc.NewServer()
	sandboxv1.RegisterExtensionServiceServer(srv, ts)
	go srv.Serve(lis)
	defer srv.Stop()

	sc := NewSupervised(SupervisedConfig{Addr: lis.Addr().String(), Token: "s3cret", External: true})
	defer sc.Shutdown()
	if _, err := sc.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := <-ts.got; len(got) != 1 || got[0] != "Bearer s3cret" {
		t.Fatalf("authorization = %v", got)
	}
}

func TestExternalSandboxAttachesLater(t *testing.T) {
	sc := NewSupervised(SupervisedConfig{External: true})
	defer sc.Shutdown()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := sc.Ensure(ctx); !errors.Is(err, ErrHostNotAttached) {
		t.Fatalf("Ensure before Attach = %v, want ErrHostNotAttached", err)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ts := &tokenServer{got: make(chan []string, 4)}
	srv := grpc.NewServer()
	sandboxv1.RegisterExtensionServiceServer(srv, ts)
	go srv.Serve(lis)
	defer srv.Stop()

	if err := sc.Attach(lis.Addr().String(), "later"); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := <-ts.got; len(got) != 1 || got[0] != "Bearer later" {
		t.Fatalf("authorization = %v", got)
	}
}

func TestAttachRejectsSpawnedSandbox(t *testing.T) {
	sc := NewSupervised(SupervisedConfig{Addr: "127.0.0.1:1"})
	defer sc.Shutdown()
	if err := sc.Attach("127.0.0.1:2", "x"); err == nil {
		t.Fatal("Attach succeeded on a sandbox this process spawns")
	}
}

type lazyExtensionServer struct {
	sandboxv1.UnimplementedExtensionServiceServer
	loads       atomic.Int32
	searches    atomic.Int32
	unloads     atomic.Int32
	failFirst   bool
	emptyFirst  bool
	loadDelay   time.Duration
	searchIDs   chan string
}

func (s *lazyExtensionServer) LoadExtensions(ctx context.Context, request *sandboxv1.LoadExtensionsRequest) (*sandboxv1.ExtensionList, error) {
	attempt := s.loads.Add(1)
	if s.failFirst && attempt == 1 {
		return nil, status.Error(codes.Unavailable, "temporary fixture failure")
	}
	if s.emptyFirst && attempt == 1 {
		return &sandboxv1.ExtensionList{}, nil
	}
	if s.loadDelay > 0 {
		select {
		case <-time.After(s.loadDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	response := &sandboxv1.ExtensionList{}
	for _, extension := range request.GetExtensions() {
		response.Extensions = append(response.Extensions, &sandboxv1.Extension{
			Id: extension.GetExtensionId(), SourceId: 100 + int64(attempt), Lang: "en",
		})
	}
	return response, nil
}

func (s *lazyExtensionServer) Search(_ context.Context, request *sandboxv1.SearchRequest) (*sandboxv1.SearchResponse, error) {
	s.searches.Add(1)
	if s.searchIDs != nil {
		s.searchIDs <- request.GetExtensionId()
	}
	return &sandboxv1.SearchResponse{}, nil
}

func (s *lazyExtensionServer) UnloadExtension(context.Context, *sandboxv1.ExtensionRequest) (*sandboxv1.Empty, error) {
	s.unloads.Add(1)
	return &sandboxv1.Empty{}, nil
}

func newLazyLoadClient(t *testing.T, implementation *lazyExtensionServer) *Client {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	sandboxv1.RegisterExtensionServiceServer(server, implementation)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	client, err := NewClient(listener.Addr().String(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestExtensionFirstUseSharesOneLoadAcrossConcurrentLanguageVariants(t *testing.T) {
	implementation := &lazyExtensionServer{loadDelay: 100 * time.Millisecond, searchIDs: make(chan string, 16)}
	client := newLazyLoadClient(t, implementation)
	var resolutions atomic.Int32
	var observations atomic.Int32
	client.setExtensionLoadHooks(func(_ context.Context, requested string) (string, *sandboxv1.ExtensionToLoad, error) {
		resolutions.Add(1)
		if requested != "legacy-package" {
			return "", nil, fmt.Errorf("resolver received %q, want base ID legacy-package", requested)
		}
		return "runtime-42", &sandboxv1.ExtensionToLoad{
			ExtensionId: "runtime-42", JarPath: "/cache/extension.apk", ContentType: sandboxv1.ContentType_MANGA,
		}, nil
	}, func(_ context.Context, id string, loaded *sandboxv1.ExtensionList) {
		if id != "runtime-42" || len(loaded.GetExtensions()) != 1 {
			t.Errorf("observer received id=%q loaded=%v", id, loaded)
		}
		observations.Add(1)
	})

	const workers = 16
	start := make(chan struct{})
	var wait sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			<-start
			sourceID := 100 + index%2
			_, err := client.Search(context.Background(), fmt.Sprintf("legacy-package@%d", sourceID), "query", 1, nil)
			errs <- err
		}(i)
	}
	close(start)
	wait.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	if got := implementation.loads.Load(); got != 1 {
		t.Fatalf("LoadExtensions calls = %d, want 1", got)
	}
	if got := resolutions.Load(); got != 2 {
		t.Fatalf("resolver calls = %d, want 2 (initial canonical lookup + refresh under the per-extension lock)", got)
	}
	if got := observations.Load(); got != 1 {
		t.Fatalf("loaded observers = %d, want 1", got)
	}
	if got := implementation.searches.Load(); got != workers {
		t.Fatalf("Search calls = %d, want %d", got, workers)
	}
	for i := 0; i < workers; i++ {
		id := <-implementation.searchIDs
		if id != "runtime-42@100" && id != "runtime-42@101" {
			t.Fatalf("Search received non-canonical ID %q", id)
		}
	}
}

func TestExtensionFirstUseRetriesAfterLoadFailure(t *testing.T) {
	implementation := &lazyExtensionServer{failFirst: true}
	client := newLazyLoadClient(t, implementation)
	var resolutions atomic.Int32
	client.setExtensionLoadHooks(func(_ context.Context, _ string) (string, *sandboxv1.ExtensionToLoad, error) {
		resolutions.Add(1)
		return "runtime-9", &sandboxv1.ExtensionToLoad{
			ExtensionId: "runtime-9", JarPath: "/cache/extension.jar", ContentType: sandboxv1.ContentType_MANGA,
		}, nil
	}, nil)

	if _, err := client.Search(context.Background(), "runtime-9", "query", 1, nil); status.Code(err) != codes.Unavailable {
		t.Fatalf("first Search error = %v, want Unavailable", err)
	}
	if _, err := client.Search(context.Background(), "runtime-9", "query", 1, nil); err != nil {
		t.Fatalf("second Search after retry: %v", err)
	}
	if got := implementation.loads.Load(); got != 2 {
		t.Fatalf("LoadExtensions calls = %d, want 2", got)
	}
	if got := implementation.searches.Load(); got != 1 {
		t.Fatalf("Search calls = %d, want 1 after the failed load", got)
	}
	if got := resolutions.Load(); got != 4 {
		t.Fatalf("resolver calls = %d, want 4 across two attempts and their locked refreshes", got)
	}
}

func TestExplicitLoadAndUnloadUpdateFirstUseCache(t *testing.T) {
	implementation := &lazyExtensionServer{}
	client := newLazyLoadClient(t, implementation)
	var resolutions atomic.Int32
	client.setExtensionLoadHooks(func(_ context.Context, id string) (string, *sandboxv1.ExtensionToLoad, error) {
		resolutions.Add(1)
		return id, &sandboxv1.ExtensionToLoad{ExtensionId: id, JarPath: "/cache/extension.apk"}, nil
	}, nil)

	if _, err := client.LoadExtensions(context.Background(), []*sandboxv1.ExtensionToLoad{{
		ExtensionId: "runtime-17", JarPath: "/cache/extension.apk",
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Search(context.Background(), "runtime-17", "query", 1, nil); err != nil {
		t.Fatal(err)
	}
	if got := resolutions.Load(); got != 0 {
		t.Fatalf("resolver calls after explicit install = %d, want 0", got)
	}

	if _, err := client.UnloadExtension(context.Background(), "runtime-17"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Search(context.Background(), "runtime-17", "query", 1, nil); err != nil {
		t.Fatal(err)
	}
	if got := resolutions.Load(); got != 2 {
		t.Fatalf("resolver calls after unload = %d, want 2 (canonical lookup + locked refresh)", got)
	}
	if got := implementation.loads.Load(); got != 2 {
		t.Fatalf("LoadExtensions calls = %d, want explicit load + lazy reload", got)
	}
}


func TestExtensionFirstUseRetriesWhenSandboxReturnsNoLoadedSource(t *testing.T) {
	implementation := &lazyExtensionServer{emptyFirst: true}
	client := newLazyLoadClient(t, implementation)
	client.setExtensionLoadHooks(func(_ context.Context, id string) (string, *sandboxv1.ExtensionToLoad, error) {
		return id, &sandboxv1.ExtensionToLoad{
			ExtensionId: id, JarPath: "/cache/extension.apk", ContentType: sandboxv1.ContentType_MANGA,
		}, nil
	}, nil)

	if _, err := client.Search(context.Background(), "runtime-empty", "query", 1, nil); err == nil {
		t.Fatal("first Search succeeded even though the sandbox returned no source variant")
	}
	if _, err := client.Search(context.Background(), "runtime-empty", "query", 1, nil); err != nil {
		t.Fatalf("second Search after empty load response: %v", err)
	}
	if got := implementation.loads.Load(); got != 2 {
		t.Fatalf("LoadExtensions calls = %d, want 2", got)
	}
	if got := implementation.searches.Load(); got != 1 {
		t.Fatalf("Search calls = %d, want 1", got)
	}
}


func TestConcurrentLegacyAndRuntimeAliasesShareTheSameLoad(t *testing.T) {
	implementation := &lazyExtensionServer{loadDelay: 100 * time.Millisecond, searchIDs: make(chan string, 16)}
	client := newLazyLoadClient(t, implementation)
	var resolutions atomic.Int32
	client.setExtensionLoadHooks(func(_ context.Context, requested string) (string, *sandboxv1.ExtensionToLoad, error) {
		resolutions.Add(1)
		if requested != "legacy-package" && requested != "runtime-42" {
			return "", nil, fmt.Errorf("unexpected requested ID %q", requested)
		}
		return "runtime-42", &sandboxv1.ExtensionToLoad{
			ExtensionId: "runtime-42", JarPath: "/cache/extension.apk", ContentType: sandboxv1.ContentType_MANGA,
		}, nil
	}, nil)

	const workers = 16
	start := make(chan struct{})
	var wait sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			<-start
			id := "legacy-package"
			if index%2 == 1 {
				id = "runtime-42"
			}
			_, err := client.Search(context.Background(), id, "query", 1, nil)
			errs <- err
		}(i)
	}
	close(start)
	wait.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	if got := implementation.loads.Load(); got != 1 {
		t.Fatalf("LoadExtensions calls = %d, want 1 across aliases", got)
	}
	if got := implementation.searches.Load(); got != workers {
		t.Fatalf("Search calls = %d, want %d", got, workers)
	}
	for i := 0; i < workers; i++ {
		if id := <-implementation.searchIDs; id != "runtime-42" {
			t.Fatalf("Search received %q, want canonical runtime ID", id)
		}
	}
}

