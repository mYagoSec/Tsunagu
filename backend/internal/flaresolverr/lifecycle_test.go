package flaresolverr

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestShutdownCancelsBackgroundTasks(t *testing.T) {
	manager := NewManager(t.TempDir())
	started := make(chan struct{})
	finished := make(chan struct{})

	if !manager.goBackground(func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		close(finished)
	}) {
		t.Fatal("background task was rejected before shutdown")
	}

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("background task did not start")
	}

	manager.Shutdown()

	select {
	case <-finished:
	default:
		t.Fatal("Shutdown returned before its background task exited")
	}
	if manager.goBackground(func(context.Context) {
		t.Error("task ran after manager shutdown")
	}) {
		t.Fatal("manager accepted new background work after shutdown")
	}
	if err := manager.Install(context.Background()); err == nil {
		t.Fatal("Install succeeded after manager shutdown")
	}
}

func TestWaitHealthyDoesNotAdoptAnUnmanagedListener(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}))
	defer server.Close()

	_, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}

	manager := NewManager(t.TempDir())
	manager.port = port
	manager.mu.Lock()
	manager.mode = ModeManaged
	manager.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err = manager.waitHealthy(ctx, time.Second)
	if err == nil {
		t.Fatal("waitHealthy accepted a healthy listener that is not managed by this process")
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("health endpoint received %d requests; managed process ownership should be checked first", got)
	}
}
