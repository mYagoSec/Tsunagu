package server

import (
	"reflect"
	"testing"
)

func TestBuildLegacyArtifactRuntimeIDsRequiresOneDatabaseRow(t *testing.T) {
	rows := []legacyArtifactExtensionRow{
		{id: 42, packageName: "reader.one", packageCount: 1},
		{id: 91, packageName: "reader.two", packageCount: 1},
		{id: 105, packageName: "reader.duplicate", packageCount: 2},
		{id: 106, packageName: "reader.duplicate", packageCount: 2},
		{id: 107, packageName: "reader.invalid/id", packageCount: 1},
		{id: 0, packageName: "reader.zero", packageCount: 1},
		{id: 108, packageName: "reader.one", packageCount: 1},
	}
	got := buildLegacyArtifactRuntimeIDs(rows)
	want := map[string]string{"reader.two": "ext-91"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("legacy runtime map = %#v, want %#v", got, want)
	}
}

func TestEncodeLegacyArtifactRuntimeIDMapIsDeterministic(t *testing.T) {
	got := string(encodeLegacyArtifactRuntimeIDMap(map[string]string{
		"reader.two": "ext-91",
		"reader.one": "ext-42",
	}))
	want := "reader.one\text-42\nreader.two\text-91\n"
	if got != want {
		t.Fatalf("encoded map = %q, want %q", got, want)
	}
}
