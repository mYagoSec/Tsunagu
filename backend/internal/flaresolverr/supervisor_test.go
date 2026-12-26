package flaresolverr

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestManagedSupervisorRestartsExitedProcess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses a small executable Python HTTP fixture on Linux")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not available for the process fixture")
	}
	asset, ok := platformAsset()
	if !ok {
		t.Skip("managed FlareSolverr is not supported on this platform")
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, asset.binRel)
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(filepath.Dir(bin), "health_fixture.py")
	pythonSource := `from http.server import BaseHTTPRequestHandler, HTTPServer
import os

class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path != "/health":
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(b'{"status":"ok"}')
    def log_message(self, *_):
        pass

HTTPServer(("127.0.0.1", int(os.environ["PORT"])), Handler).serve_forever()
`
	if err := os.WriteFile(fixture, []byte(pythonSource), 0o644); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nexec %q %q\n", python, fixture)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "VERSION"), []byte(PinnedVersion), 0o644); err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	manager := NewManager(dir)
	manager.port = port
	manager.idleTimeout = 100 * time.Millisecond
	manager.ApplyConfig(ModeManaged, "")
	defer manager.Shutdown()

	// Managed mode is configured at startup, but must not install or launch
	// the browser until a real Cloudflare request asks for it.
	manager.lifecycleMu.Lock()
	supervisorStarted := manager.supervisorStarted
	manager.lifecycleMu.Unlock()
	if supervisorStarted || manager.Running() || manager.downloading.Load() {
		t.Fatal("ApplyConfig started FlareSolverr without request demand")
	}

	release := manager.beginManagedUse()
	defer release()
	manager.startManagedSupervisor()

	firstPID := waitForHealthyManagedPID(t, manager, 0)
	manager.mu.Lock()
	firstProcess := manager.cmd.Process
	manager.mu.Unlock()
	if err := firstProcess.Kill(); err != nil {
		t.Fatalf("kill first managed process: %v", err)
	}

	secondPID := waitForHealthyManagedPID(t, manager, firstPID)
	if secondPID == firstPID {
		t.Fatalf("supervisor did not replace exited process %d", firstPID)
	}

	// Once the final request releases its lease, the browser is stopped after
	// the grace period and remains dormant instead of being restarted.
	release()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && manager.Running() {
		time.Sleep(20 * time.Millisecond)
	}
	if manager.Running() {
		t.Fatal("managed FlareSolverr remained running after its idle timeout")
	}
	time.Sleep(150 * time.Millisecond)
	if manager.Running() {
		t.Fatal("managed FlareSolverr restarted with no active request")
	}
}

func waitForHealthyManagedPID(t *testing.T, manager *Manager, previousPID int) int {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		manager.mu.Lock()
		var pid int
		if manager.cmd != nil && manager.cmd.Process != nil {
			pid = manager.cmd.Process.Pid
		}
		manager.mu.Unlock()
		if pid > 0 && pid != previousPID {
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			healthy := manager.pingLocal(ctx)
			cancel()
			if healthy {
				return pid
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("managed FlareSolverr did not become healthy (previous PID %d); state=%+v", previousPID, manager.Status(context.Background()))
	return 0
}

func TestWaitManagedRunningDoesNotReportUnexpectedExitAfterDisable(t *testing.T) {
	manager := NewManager(t.TempDir())
	defer manager.Shutdown()

	manager.mu.Lock()
	manager.mode = ModeDisabled
	manager.mu.Unlock()

	if !manager.waitManagedRunning(context.Background()) {
		t.Fatal("waitManagedRunning should return when managed mode is disabled")
	}
	if got := manager.errStr(); got != "" {
		t.Fatalf("disabled managed solver reported an unexpected exit: %q", got)
	}
}

func TestAlwaysReadyManagedSupervisorStartsAtStartupAndStaysReadyWithoutDemand(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses a small executable Python HTTP fixture on Linux")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not available for the process fixture")
	}
	asset, ok := platformAsset()
	if !ok {
		t.Skip("managed FlareSolverr is not supported on this platform")
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, asset.binRel)
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(filepath.Dir(bin), "health_fixture.py")
	pythonSource := `from http.server import BaseHTTPRequestHandler, HTTPServer
import os

class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path != "/health":
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(b'{"status":"ok"}')
    def log_message(self, *_):
        pass

HTTPServer(("127.0.0.1", int(os.environ["PORT"])), Handler).serve_forever()
`
	if err := os.WriteFile(fixture, []byte(pythonSource), 0o644); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nexec %q %q\n", python, fixture)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "VERSION"), []byte(PinnedVersion), 0o644); err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	manager := NewManager(dir)
	manager.port = port
	manager.idleTimeout = 100 * time.Millisecond
	defer manager.Shutdown()
	manager.ApplyConfigWithAlwaysReady(ModeManaged, "", true)

	waitForHealthyManagedPID(t, manager, 0)
	// The idle timeout is intentionally much shorter than this observation
	// window: desktop always-ready mode must not shut the service down.
	time.Sleep(250 * time.Millisecond)
	if !manager.Running() {
		t.Fatal("always-ready managed FlareSolverr stopped while the app session was idle")
	}
	status := manager.Status(context.Background())
	if status.State != "RUNNING" || !status.Reachable {
		t.Fatalf("always-ready status = %q reachable=%v, want RUNNING and healthy", status.State, status.Reachable)
	}
}

func TestApplyConfigManagedStaysDormantWithoutRequests(t *testing.T) {
	manager := NewManager(t.TempDir())
	defer manager.Shutdown()

	manager.ApplyConfig(ModeManaged, "")
	manager.lifecycleMu.Lock()
	started := manager.supervisorStarted
	manager.lifecycleMu.Unlock()

	if started {
		t.Fatal("managed supervisor started during configuration")
	}
	if manager.Running() || manager.downloading.Load() {
		t.Fatal("managed browser started or installed without an actual request")
	}
}

func TestWaitManagedReadyReturnsWhenStartupFailureIsKnown(t *testing.T) {
	manager := NewManager(t.TempDir())
	manager.mu.Lock()
	manager.mode = ModeManaged
	manager.mu.Unlock()
	manager.setErr("private startup detail")

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	defer manager.Shutdown()

	started := time.Now()
	err := manager.waitManagedReady(ctx)
	if err == nil || err.Error() != "managed FlareSolverr is unavailable" {
		t.Fatalf("waitManagedReady error = %v, want generic unavailable error", err)
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("waitManagedReady took %s after a startup failure was already known", elapsed)
	}
}

func TestWaitManagedReadyHasAnIndependentDeadline(t *testing.T) {
	manager := NewManager(t.TempDir())
	manager.mu.Lock()
	manager.mode = ModeManaged
	manager.mu.Unlock()
	// Prevent the background supervisor from starting a real installation in this unit test.
	manager.downloading.Store(true)
	defer manager.Shutdown()

	timeout := 25 * time.Millisecond
	started := time.Now()
	err := manager.waitManagedReadyWithTimeout(context.Background(), timeout)
	if err == nil || !strings.Contains(err.Error(), "did not become ready within 25ms") {
		t.Fatalf("waitManagedReady error = %v, want bounded timeout", err)
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("waitManagedReady exceeded its deadline by too much: %s", elapsed)
	}
}

func TestSolveHandlerWaitsForInitialManagedInstall(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses a small executable Python HTTP fixture on Linux")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not available for the process fixture")
	}
	asset, ok := platformAsset()
	if !ok {
		t.Skip("managed FlareSolverr is not supported on this platform")
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, asset.binRel)
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(filepath.Dir(bin), "health_fixture.py")
	pythonSource := `from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import os

class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path != "/health":
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(b'{"status":"ok"}')
    def do_POST(self):
        if self.path != "/v1":
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps({"status":"ok","solution":{"url":"https://example.com","status":200,"response":"ready","userAgent":"test-agent","cookies":[]}}).encode())
    def log_message(self, *_):
        pass

HTTPServer(("127.0.0.1", int(os.environ["PORT"])), Handler).serve_forever()
`
	if err := os.WriteFile(fixture, []byte(pythonSource), 0o644); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nexec %q %q\n", python, fixture)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	manager := NewManager(dir)
	manager.port = port
	// Hold the supervisor at the same state as the first download. The fixture
	// becomes the installed binary after a short delay, without using the network.
	manager.downloading.Store(true)
	manager.ApplyConfig(ModeManaged, "")
	defer manager.Shutdown()

	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = os.WriteFile(bin, []byte(script), 0o755)
		_ = os.WriteFile(manager.versionFile(), []byte(PinnedVersion), 0o644)
		manager.downloading.Store(false)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/internal/flaresolverr/v1", strings.NewReader(`{"cmd":"request.get","url":"https://example.com"}`)).WithContext(ctx)
	req.RemoteAddr = "127.0.0.1:1234"
	recorder := httptest.NewRecorder()
	manager.SolveHandler("/internal/flaresolverr").ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("SolveHandler status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "ready") {
		t.Fatalf("SolveHandler did not proxy FlareSolverr response: %s", recorder.Body.String())
	}
	if status := manager.Status(context.Background()); status.State != "RUNNING" || !status.Reachable {
		t.Fatalf("managed FlareSolverr is not healthy after waiting: state=%s reachable=%v", status.State, status.Reachable)
	}
}

