package backup

import (
	"bytes"
	"testing"

	"tsunagu/backend/internal/backup/mihonpb"
)

func TestMokuArchiveV2RoundTripPortableData(t *testing.T) {
	library, err := WriteMihonBytes(&mihonpb.Backup{Manga: []*mihonpb.BackupManga{{
		Source: 123, Url: "/series/one", Title: "Example",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	settings := []byte(`{"storeVersion":2,"settings":{"theme":"dark"}}`)
	archiveBytes, err := WriteMokuArchive(
		library,
		nil,
		[]MokuArchiveRepositoryInfo{{IndexURL: "https://example.com/index.min.json", Name: "Example Repo", ContentType: "manga"}},
		[]MokuArchiveExtension{{
			MokuArchiveExtensionInfo: MokuArchiveExtensionInfo{
				PackageName: "eu.example.extension", Name: "Example Source", Version: "1.2.3",
				InstalledVersion: "1.2.3", ContentType: "manga", Lang: "en",
				SourceID: 123, RepositoryIndexURL: "https://example.com/index.min.json", Enabled: true,
				BinaryType: "apk",
			},
			Bytes: []byte("extension binary fixture"),
		}},
		settings,
	)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ReadMokuArchive(archiveBytes)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Manifest.Version != 2 || len(parsed.Extensions) != 1 || len(parsed.Manifest.Repositories) != 1 {
		t.Fatalf("unexpected portable archive: version=%d extensions=%d repositories=%d",
			parsed.Manifest.Version, len(parsed.Extensions), len(parsed.Manifest.Repositories))
	}
	if parsed.Extensions[0].PackageName != "eu.example.extension" || !bytes.Equal(parsed.Extensions[0].Bytes, []byte("extension binary fixture")) {
		t.Fatalf("extension binary was not preserved: %+v", parsed.Extensions[0].MokuArchiveExtensionInfo)
	}
	if !bytes.Equal(parsed.Settings, settings) {
		t.Fatalf("settings were not preserved: %s", parsed.Settings)
	}
}

func TestMokuArchiveV2RejectsInvalidSettings(t *testing.T) {
	library, err := WriteMihonBytes(&mihonpb.Backup{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WriteMokuArchive(library, nil, nil, nil, []byte("[]")); err == nil {
		t.Fatal("expected non-object settings JSON to be rejected")
	}
}

func TestMokuArchiveV2RejectsUnsafePackageName(t *testing.T) {
	library, err := WriteMihonBytes(&mihonpb.Backup{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = WriteMokuArchive(library, nil, nil, []MokuArchiveExtension{{
		MokuArchiveExtensionInfo: MokuArchiveExtensionInfo{
			PackageName: "../escape", Name: "Bad", ContentType: "manga", BinaryType: "apk",
		},
		Bytes: []byte("binary"),
	}}, []byte(`{"storeVersion":2,"settings":{}}`))
	if err == nil {
		t.Fatal("expected an unsafe package name to be rejected")
	}
}
