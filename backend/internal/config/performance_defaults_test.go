package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMetadataBackfillDefaultsOffAndCanBeEnabled(t *testing.T) {
	if Defaults().MetadataBackfill {
		t.Fatal("metadata backfill should be disabled by default")
	}

	path := filepath.Join(t.TempDir(), "tsunagu.toml")
	if err := os.WriteFile(path, []byte("metadata_backfill = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, _, _, err := Load(Options{ConfigPath: path})
	if err != nil {
		t.Fatalf("load explicit metadata backfill setting: %v", err)
	}
	if !cfg.MetadataBackfill {
		t.Fatal("an explicit metadata_backfill = true setting must remain enabled")
	}
}

func TestSandboxIdleTimeoutDefaultsToFiveMinutesAndPreservesExplicitValue(t *testing.T) {
	if got := Defaults().IdleTimeoutMin; got != 5 {
		t.Fatalf("default idle timeout = %d, want 5 minutes", got)
	}

	path := filepath.Join(t.TempDir(), "tsunagu.toml")
	if err := os.WriteFile(path, []byte("idle_timeout_minutes = 15\\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, _, _, err := Load(Options{ConfigPath: path})
	if err != nil {
		t.Fatalf("load explicit idle timeout: %v", err)
	}
	if cfg.IdleTimeoutMin != 15 {
		t.Fatalf("explicit idle timeout = %d, want 15 minutes", cfg.IdleTimeoutMin)
	}
}
