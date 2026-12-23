package sync

import (
	"errors"
	"testing"

	"tsunagu/backend/internal/db/sqlcgen"
)

func TestFindRepositoryByIdentityUsesCanonicalRemoteURL(t *testing.T) {
	rows := []sqlcgen.Repository{
		{ID: 11, IndexUrl: "https://account:secret@EXAMPLE.com:443/index.min.json#display"},
		{ID: 12, IndexUrl: "local:sideload"},
	}
	got, found, err := findRepositoryByIdentity("https://example.COM/index.min.json", rows)
	if err != nil {
		t.Fatalf("find canonical repository: %v", err)
	}
	if !found || got.ID != 11 {
		t.Fatalf("canonical match = (%+v, %v), want repository 11", got, found)
	}
}

func TestFindRepositoryByIdentityDoesNotMergeDifferentPathsOrQueries(t *testing.T) {
	rows := []sqlcgen.Repository{
		{ID: 11, IndexUrl: "https://example.com/index.min.json?token=alpha"},
		{ID: 12, IndexUrl: "https://example.com/mirror/index.min.json?token=beta"},
	}
	for _, candidate := range []string{
		"https://example.com/index.min.json?token=beta",
		"https://example.com/mirror/index.min.json?token=alpha",
	} {
		if _, found, err := findRepositoryByIdentity(candidate, rows); err != nil {
			t.Fatalf("find %q: %v", candidate, err)
		} else if found {
			t.Fatalf("different path/query %q was merged with an existing repository", candidate)
		}
	}
}

func TestFindRepositoryByIdentityRejectsExistingCanonicalCollision(t *testing.T) {
	rows := []sqlcgen.Repository{
		{ID: 11, IndexUrl: "https://EXAMPLE.com:443/index.min.json"},
		{ID: 12, IndexUrl: "https://example.com/index.min.json#second"},
	}
	if _, _, err := findRepositoryByIdentity("https://example.com/index.min.json", rows); !errors.Is(err, ErrAmbiguousRepositoryIdentity) {
		t.Fatalf("canonical collision error = %v, want ErrAmbiguousRepositoryIdentity", err)
	}
}

func TestFindRepositoryByIdentityDoesNotMatchLocalSideloadNamespace(t *testing.T) {
	rows := []sqlcgen.Repository{
		{ID: 1, IndexUrl: "local:sideload"},
	}
	if _, found, err := findRepositoryByIdentity("https://example.com/index.min.json", rows); err != nil {
		t.Fatal(err)
	} else if found {
		t.Fatal("remote repository was matched to the local sideload namespace")
	}
}

func TestFindRepositoryByIdentityRejectsInvalidPersistedRemoteURL(t *testing.T) {
	rows := []sqlcgen.Repository{
		{ID: 11, IndexUrl: "not-a-valid-index-url"},
	}
	if _, _, err := findRepositoryByIdentity("https://example.com/index.min.json", rows); err == nil {
		t.Fatal("invalid saved remote URL was silently ignored")
	}
}
