package mokusync

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"tsunagu/backend/internal/repository"
)

func testRepositoryKey() string {
	return "repo:v1:" + strings.Repeat("a", 64)
}

func TestSourceIdentityV2RoundTripsOpaqueFields(t *testing.T) {
	want := SourceIdentityV2{
		RepositoryKey: testRepositoryKey(),
		PackageName:   "eu.example.shared:reader|variant",
		SourceID:      987654321,
		ExternalID:    "/manga/one\x1fpiece?redirect=https://example.test/a:b&lang=pt-BR",
	}
	key, err := encodeSourceIdentityV2(want)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, sourceIdentityV2Prefix) {
		t.Fatalf("encoded key %q does not have the source v2 prefix", key)
	}
	got, err := decodeSourceIdentityV2(key)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("round trip = %+v, want %+v", got, want)
	}
}

func TestSourceIdentityV2SeparatesEveryIdentityComponent(t *testing.T) {
	base := SourceIdentityV2{
		RepositoryKey: testRepositoryKey(),
		PackageName:   "eu.example.shared",
		SourceID:      42,
		ExternalID:    "/same-entry",
	}
	baseKey, err := encodeSourceIdentityV2(base)
	if err != nil {
		t.Fatal(err)
	}
	alternates := []SourceIdentityV2{
		{RepositoryKey: "repo:v1:" + strings.Repeat("b", 64), PackageName: base.PackageName, SourceID: base.SourceID, ExternalID: base.ExternalID},
		{RepositoryKey: base.RepositoryKey, PackageName: "eu.example.other", SourceID: base.SourceID, ExternalID: base.ExternalID},
		{RepositoryKey: base.RepositoryKey, PackageName: base.PackageName, SourceID: 43, ExternalID: base.ExternalID},
		{RepositoryKey: base.RepositoryKey, PackageName: base.PackageName, SourceID: base.SourceID, ExternalID: "/other-entry"},
	}
	for _, alternate := range alternates {
		got, err := encodeSourceIdentityV2(alternate)
		if err != nil {
			t.Fatalf("encode alternate %+v: %v", alternate, err)
		}
		if got == baseKey {
			t.Errorf("different source identity %+v collided with the base key", alternate)
		}
	}
}

func TestChapterIdentityV2BindsChapterToFullSource(t *testing.T) {
	source := SourceIdentityV2{
		RepositoryKey: repository.SideloadRepositoryKey,
		PackageName:   "eu.example.sideload",
		SourceID:      7,
		ExternalID:    "/series/one",
	}
	sourceKey, err := encodeSourceIdentityV2(source)
	if err != nil {
		t.Fatal(err)
	}
	chapterKey, err := encodeChapterIdentityV2(sourceKey, "/series/one/chapter:1")
	if err != nil {
		t.Fatal(err)
	}
	gotSource, gotChapter, err := decodeChapterIdentityV2(chapterKey)
	if err != nil {
		t.Fatal(err)
	}
	if gotSource != sourceKey || gotChapter != "/series/one/chapter:1" {
		t.Fatalf("chapter key decoded to (%q, %q), want (%q, %q)", gotSource, gotChapter, sourceKey, "/series/one/chapter:1")
	}
}

func TestSourceIdentityV2RejectsAmbiguousOrNonCanonicalInput(t *testing.T) {
	validFields := []string{testRepositoryKey(), "eu.example.shared", "42", "/entry"}
	raw, err := json.Marshal(validFields)
	if err != nil {
		t.Fatal(err)
	}
	invalid := []string{
		"moku-sync:v1:eu.example.shared\x1f/entry",
		sourceIdentityV2Prefix,
		sourceIdentityV2Prefix + "not-base64!",
		sourceIdentityV2Prefix + base64.RawURLEncoding.EncodeToString([]byte(" [\"x\"]")),
		sourceIdentityV2Prefix + base64.RawURLEncoding.EncodeToString(raw[:len(raw)-1]),
		sourceIdentityV2Prefix + base64.RawURLEncoding.EncodeToString(mustJSONForIdentityTest(t, []string{testRepositoryKey(), "eu.example.shared", "042", "/entry"})),
	}
	for _, key := range invalid {
		if _, err := decodeSourceIdentityV2(key); err == nil {
			t.Errorf("decodeSourceIdentityV2(%q) unexpectedly succeeded", key)
		}
	}
}

func TestSourceIdentityV2RejectsIncompleteIdentity(t *testing.T) {
	tests := []struct {
		name     string
		identity SourceIdentityV2
	}{
		{name: "empty repository", identity: SourceIdentityV2{PackageName: "eu.example.x", SourceID: 1, ExternalID: "/x"}},
		{name: "bad repository digest", identity: SourceIdentityV2{RepositoryKey: "repo:v1:short", PackageName: "eu.example.x", SourceID: 1, ExternalID: "/x"}},
		{name: "empty package", identity: SourceIdentityV2{RepositoryKey: testRepositoryKey(), SourceID: 1, ExternalID: "/x"}},
		{name: "empty external ID", identity: SourceIdentityV2{RepositoryKey: testRepositoryKey(), PackageName: "eu.example.x", SourceID: 1}},
		{name: "unknown source ID", identity: SourceIdentityV2{RepositoryKey: testRepositoryKey(), PackageName: "eu.example.x", ExternalID: "/x"}},
		{name: "negative source ID", identity: SourceIdentityV2{RepositoryKey: testRepositoryKey(), PackageName: "eu.example.x", SourceID: -1, ExternalID: "/x"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := encodeSourceIdentityV2(test.identity); err == nil {
				t.Fatal("encodeSourceIdentityV2 unexpectedly succeeded")
			}
		})
	}
}

func TestRepositoryAwareOperationsAreDetectedByCapabilityGate(t *testing.T) {
	sourceKey, err := encodeSourceIdentityV2(SourceIdentityV2{
		RepositoryKey: testRepositoryKey(),
		PackageName:   "eu.example.shared",
		SourceID:      42,
		ExternalID:    "/series/one",
	})
	if err != nil {
		t.Fatal(err)
	}
	chapterKey, err := encodeChapterIdentityV2(sourceKey, "/series/one/chapter-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range []Op{
		{Kind: KindTitleSource, Field: sourceKey, Type: OpAdd},
		{Kind: KindChapter, Key: chapterKey, Field: "position", Type: OpSet},
		{Kind: KindTitleOrder, Key: "legacy-title-key", Field: "order", Type: OpSet,
			Value: mustJSONForIdentityTest(t, []string{sourceKey})},
	} {
		if !operationUsesRepositorySourceV2(operation) {
			t.Errorf("operation %+v was not recognized as repository-aware", operation)
		}
	}
	if operationUsesRepositorySourceV2(Op{Kind: KindChapter, Key: "eu.example.shared\x1f/series/one\x1f/chapter-1"}) {
		t.Fatal("legacy v1 chapter key was incorrectly recognized as v2")
	}
}

func mustJSONForIdentityTest(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
