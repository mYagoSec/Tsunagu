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
