package flaresolverr

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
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
