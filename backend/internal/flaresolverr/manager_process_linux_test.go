//go:build linux

package flaresolverr

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestShutdownReapsManagedProcess(t *testing.T) {
	asset, ok := platformAsset()
	if !ok {
		t.Skip("no managed FlareSolverr binary for this Linux architecture")
	}

	dir := t.TempDir()
	binary := filepath.Join(dir, asset.binRel)
	if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
		t.Fatal(err)
	}

	childPIDFile := filepath.Join(dir, "child.pid")
	script := "#!/bin/sh\n" +
		"sleep 60 &\n" +
		"child=$!\n" +
		"printf '%s' \"$child\" > '" + childPIDFile + "'\n" +
		"wait\n"
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	manager := NewManager(dir)
	manager.mu.Lock()
	manager.mode = ModeManaged
	if err := manager.startLocked(); err != nil {
		manager.mu.Unlock()
		t.Fatalf("startLocked: %v", err)
	}
	done := manager.cmdDone
	manager.mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(childPIDFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			manager.Shutdown()
			t.Fatal("managed helper process did not launch its child")
		}
		time.Sleep(10 * time.Millisecond)
	}

	manager.Shutdown()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not wait for the managed process to exit")
	}
	if manager.Running() {
		t.Fatal("managed process is still marked as running after Shutdown")
	}
}
