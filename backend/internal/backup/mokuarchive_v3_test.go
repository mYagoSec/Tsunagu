package backup

import (
	"testing"

	"tsunagu/backend/internal/backup/mihonpb"
	"tsunagu/backend/internal/repository"
)

func TestMokuArchiveV3RoundTripRepositoryAndSourceProvenance(t *testing.T) {
	indexURL := "https://reader.example/index.min.json?channel=stable"
	key, err := repository.RepositoryIdentityKey(indexURL)
	if err != nil {
		t.Fatal(err)
	}
	library, err := WriteMihonBytes(&mihonpb.Backup{Manga: []*mihonpb.BackupManga{{
		Source: 123, Url: "/series/one", Title: "Example",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	sourceVariants := []MokuArchiveSourceVariantInfo{{
		RepositoryKey: key, PackageName: "eu.example.reader", SourceID: 123,
		Name: "Example PT-BR", Lang: "pt-BR", ContentType: "manga",
		SupportsLatest: true, BaseURL: "https://reader.example", IsPreferred: true, Available: false,
	}}
	sourceProvenance := []MokuArchiveSourceProvenance{{
		SourceID: 123, URL: "/series/one", PackageName: "eu.example.reader",
		RepositoryKey: key, RepositoryName: "Example Repository", ExtensionName: "Example Extension",
	}}
	raw, err := WriteMokuArchiveV3(
		library, nil,
		[]MokuArchiveRepositoryInfo{{RepositoryKey: key, IndexURL: indexURL, Name: "Example Repository", ContentType: "manga"}},
		[]MokuArchiveExtension{{
			MokuArchiveExtensionInfo: MokuArchiveExtensionInfo{
				RepositoryKey: key, PackageName: "eu.example.reader", Name: "Example Extension",
				ContentType: "manga", SourceID: 123, RepositoryIndexURL: indexURL,
			},
		}},
		sourceVariants, sourceProvenance, []byte(`{"storeVersion":2,"settings":{}}`),
	)
	if err != nil {
		t.Fatal(err)
	}

	got, err := ReadMokuArchive(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.Manifest.Version != 3 {
		t.Fatalf("manifest version = %d, want 3", got.Manifest.Version)
	}
	if len(got.Manifest.Repositories) != 1 || got.Manifest.Repositories[0].RepositoryKey != key {
		t.Fatalf("repository identity was not preserved: %+v", got.Manifest.Repositories)
	}
	if len(got.Extensions) != 1 || got.Extensions[0].RepositoryKey != key {
		t.Fatalf("extension repository identity was not preserved: %+v", got.Extensions)
	}
	if len(got.SourceVariants) != 1 || got.SourceVariants[0].RepositoryKey != key || got.SourceVariants[0].Available {
		t.Fatalf("source variant provenance/state was not preserved: %+v", got.SourceVariants)
	}
	if len(got.SourceProvenance) != 1 || got.SourceProvenance[0].RepositoryKey != key ||
		got.SourceProvenance[0].PackageName != "eu.example.reader" {
		t.Fatalf("library source provenance was not preserved: %+v", got.SourceProvenance)
	}
}

func TestMokuArchiveV3RejectsMismatchedRepositoryKey(t *testing.T) {
	indexURL := "https://reader.example/index.min.json"
	key, err := repository.RepositoryIdentityKey(indexURL)
	if err != nil {
		t.Fatal(err)
	}
	otherKey, err := repository.RepositoryIdentityKey("https://other.example/index.min.json")
	if err != nil {
		t.Fatal(err)
	}
	library, err := WriteMihonBytes(&mihonpb.Backup{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = WriteMokuArchiveV3(
		library, nil,
		[]MokuArchiveRepositoryInfo{{RepositoryKey: key, IndexURL: indexURL, ContentType: "manga"}},
		[]MokuArchiveExtension{{
			MokuArchiveExtensionInfo: MokuArchiveExtensionInfo{
				RepositoryKey: otherKey, PackageName: "eu.example.reader", Name: "Example",
				ContentType: "manga", RepositoryIndexURL: indexURL,
			},
		}},
		nil, nil, []byte(`{"storeVersion":2,"settings":{}}`),
	)
	if err == nil {
		t.Fatal("expected an extension with a mismatched repository key to be rejected")
	}
}
