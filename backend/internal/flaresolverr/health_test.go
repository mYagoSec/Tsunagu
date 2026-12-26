package flaresolverr

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestReachableUsesHealthEndpoint(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("unexpected health path %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		called = true
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}))
	defer server.Close()

	if !reachable(context.Background(), server.URL) {
		t.Fatal("reachable returned false for a healthy FlareSolverr endpoint")
	}
	if !called {
		t.Fatal("health endpoint was not called")
	}
}

func TestReachableRejectsGenericHTTP200(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("some unrelated service"))
	}))
	defer server.Close()

	if reachable(context.Background(), server.URL) {
		t.Fatal("reachable accepted an unrelated HTTP 200 response")
	}
}

func TestExternalStatusReportsHealth(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/":
			_, _ = w.Write([]byte(`{"msg":"FlareSolverr is ready!","version":"v3.5.2"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	manager := NewManager(t.TempDir())
	manager.ApplyConfig(ModeExternal, server.URL)
	status := manager.Status(context.Background())

	if status.Mode != ModeExternal {
		t.Fatalf("mode = %q, want %q", status.Mode, ModeExternal)
	}
	if status.State != "RUNNING" || !status.Reachable {
		t.Fatalf("external status = state %q reachable %v, want RUNNING and reachable", status.State, status.Reachable)
	}
	if status.URL == nil || *status.URL != server.URL {
		t.Fatalf("url = %v, want %q", status.URL, server.URL)
	}
	if status.Version == nil || *status.Version != "v3.5.2" {
		t.Fatalf("version = %v, want v3.5.2", status.Version)
	}
}

func TestExternalStatusReportsUnreachable(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	server.Close()

	manager := NewManager(t.TempDir())
	manager.ApplyConfig(ModeExternal, url)
	status := manager.Status(context.Background())

	if status.State != "ERROR" || status.Reachable {
		t.Fatalf("external status = state %q reachable %v, want ERROR and not reachable", status.State, status.Reachable)
	}
	if status.Error == nil {
		t.Fatal("expected an explanatory external solver error")
	}
}

func TestManagedWaitReusesVerifiedExistingLocalFlareSolverr(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/":
			_, _ = w.Write([]byte(`{"msg":"FlareSolverr is ready!","version":"v3.5.2"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	manager := NewManager(t.TempDir())
	manager.mu.Lock()
	manager.mode = ModeManaged
	manager.port = mustPort(t, server.URL)
	manager.mu.Unlock()

	if err := manager.waitManagedReadyWithTimeout(context.Background(), time.Second); err != nil {
		t.Fatalf("waitManagedReadyWithTimeout error = %v, want to reuse existing FlareSolverr", err)
	}
	if manager.Running() {
		t.Fatal("existing FlareSolverr was incorrectly adopted as a manager-owned child process")
	}
	manager.lifecycleMu.Lock()
	supervisorStarted := manager.supervisorStarted
	manager.lifecycleMu.Unlock()
	if supervisorStarted {
		t.Fatal("reusing an external service should not start a managed supervisor")
	}

	manager.Shutdown()
	if !reachable(context.Background(), server.URL) {
		t.Fatal("manager shutdown stopped or interfered with the externally owned service")
	}
}

func TestAlwaysReadyManagedStartupReusesExternalLocalFlareSolverr(t *testing.T) {
	var healthHits atomic.Int32
	var rootHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			healthHits.Add(1)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/":
			rootHits.Add(1)
			_, _ = w.Write([]byte(`{"msg":"FlareSolverr is ready!","version":"v3.4.1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	manager := NewManager(t.TempDir())
	if manager.Installed() {
		t.Fatal("test requires no bundled FlareSolverr installation")
	}
	manager.mu.Lock()
	manager.port = mustPort(t, server.URL)
	manager.mu.Unlock()
	manager.ApplyConfigWithAlwaysReady(ModeManaged, "", true)
	defer manager.Shutdown()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && (healthHits.Load() == 0 || rootHits.Load() == 0) {
		time.Sleep(10 * time.Millisecond)
	}
	if healthHits.Load() == 0 || rootHits.Load() == 0 {
		t.Fatal("always-ready supervisor did not preflight the existing local FlareSolverr")
	}
	if manager.downloading.Load() {
		t.Fatal("manager started downloading despite a verified external local service")
	}
	if manager.Installed() {
		t.Fatal("manager installed a bundled copy despite a verified external local service")
	}
	if got := manager.errStr(); got != "" {
		t.Fatalf("unexpected managed error while reusing external service: %q", got)
	}
	if manager.Running() {
		t.Fatal("manager adopted the external FlareSolverr process as its own child")
	}

	status := manager.Status(context.Background())
	if status.State != "RUNNING" || !status.Reachable {
		t.Fatalf("managed status = %q reachable=%v, want RUNNING and healthy", status.State, status.Reachable)
	}
	if status.Version == nil || *status.Version != "v3.4.1" {
		t.Fatalf("managed status version = %v, want actual external version v3.4.1", status.Version)
	}

	manager.Shutdown()
	if !reachable(context.Background(), server.URL) {
		t.Fatal("manager shutdown stopped or interfered with the externally owned FlareSolverr")
	}
}

func TestManagedStatusRecognizesVerifiedExistingLocalFlareSolverr(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/":
			_, _ = w.Write([]byte(`{"msg":"FlareSolverr is ready!","version":"v9.8.7"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	manager := NewManager(t.TempDir())
	prepareInstalledManagedManager(t, manager)
	manager.mu.Lock()
	manager.mode = ModeManaged
	manager.port = mustPort(t, server.URL)
	manager.mu.Unlock()

	status := manager.Status(context.Background())
	if status.State != "RUNNING" || !status.Reachable {
		t.Fatalf("managed status = state %q reachable %v, want RUNNING and reachable", status.State, status.Reachable)
	}
	if status.Version == nil || *status.Version != "v9.8.7" {
		t.Fatalf("version = %v, want external v9.8.7 rather than pinned bundled version", status.Version)
	}
	if manager.Running() {
		t.Fatal("status check must not claim ownership of an external process")
	}
}

func prepareInstalledManagedManager(t *testing.T, manager *Manager) {
	t.Helper()
	asset, ok := platformAsset()
	if !ok {
		t.Skip("no managed FlareSolverr asset for this test platform")
	}
	bin := filepath.Join(manager.dir, asset.binRel)
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("test fixture"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manager.versionFile(), []byte(PinnedVersion), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureRunningRejectsUnverifiedLocalServiceWithoutAdoptingOrStoppingIt(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>unrelated service</html>"))
	}))
	defer server.Close()

	manager := NewManager(t.TempDir())
	prepareInstalledManagedManager(t, manager)
	manager.mu.Lock()
	manager.mode = ModeManaged
	manager.port = mustPort(t, server.URL)
	manager.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := manager.EnsureRunning(ctx)
	if err == nil || !strings.Contains(err.Error(), "could not be verified") {
		t.Fatalf("EnsureRunning error = %v, want an unverified local-service error", err)
	}
	if manager.Running() {
		t.Fatal("an unverified local service must not be adopted as a managed child")
	}

	manager.Shutdown()
	if !reachable(context.Background(), server.URL) {
		t.Fatal("manager shutdown stopped or interfered with the externally owned service")
	}
}

func TestExistingLocalFlareSolverrVerificationRejectsGenericServer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>unrelated service</html>"))
	}))
	defer server.Close()

	manager := NewManager(t.TempDir())
	manager.mu.Lock()
	manager.port = mustPort(t, server.URL)
	manager.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if manager.healthyExistingLocalFlareSolverr(ctx) {
		t.Fatal("generic local HTTP service was incorrectly identified as FlareSolverr")
	}
}

func mustPort(t *testing.T, endpoint string) int {
	t.Helper()
	parsed, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	_, rawPort, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil {
		t.Fatal(err)
	}
	return port
}
