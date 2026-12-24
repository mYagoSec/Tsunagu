package titles

import (
	"strings"
	"testing"
)

func TestSourceKeyV2IsDeterministicAndRepositoryScoped(t *testing.T) {
	base, err := SourceKeyV2("repo:v1:alpha", "org.example.reader", 42, "/entry/1")
	if err != nil {
		t.Fatal(err)
	}
	repeated, err := SourceKeyV2("repo:v1:alpha", "org.example.reader", 42, "/entry/1")
	if err != nil {
		t.Fatal(err)
	}
	if base != repeated {
		t.Fatalf("same source identity encoded differently: %q != %q", base, repeated)
	}

	tests := []struct {
		name         string
		repository   string
		packageName  string
		sourceID     int64
		externalID   string
	}{
		{name: "different repository", repository: "repo:v1:beta", packageName: "org.example.reader", sourceID: 42, externalID: "/entry/1"},
		{name: "different package", repository: "repo:v1:alpha", packageName: "org.example.other", sourceID: 42, externalID: "/entry/1"},
		{name: "different source", repository: "repo:v1:alpha", packageName: "org.example.reader", sourceID: 43, externalID: "/entry/1"},
		{name: "different entry", repository: "repo:v1:alpha", packageName: "org.example.reader", sourceID: 42, externalID: "/entry/2"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := SourceKeyV2(test.repository, test.packageName, test.sourceID, test.externalID)
			if err != nil {
				t.Fatal(err)
			}
			if got == base {
				t.Fatalf("different identity reused key %q", got)
			}
		})
	}
}

func TestSourceKeyV2UsesUnambiguousFieldBoundaries(t *testing.T) {
	left, err := SourceKeyV2("repo", "reader\x1fvariant", 7, "entry")
	if err != nil {
		t.Fatal(err)
	}
	right, err := SourceKeyV2("repo", "reader", 7, "variant\x1fentry")
	if err != nil {
		t.Fatal(err)
	}
	if left == right {
		t.Fatalf("different field tuples collided: %q", left)
	}
	if strings.Contains(left, "\x1f") || strings.Contains(right, "\x1f") {
		t.Fatal("encoded key leaked a delimiter-based field concatenation")
	}
}

func TestChapterKeyV2IncludesSourceAndChapterIdentity(t *testing.T) {
	source, err := SourceKeyV2("repo:v1:alpha", "org.example.reader", 42, "/entry/1")
	if err != nil {
		t.Fatal(err)
	}
	first, err := ChapterKeyV2("repo:v1:alpha", "org.example.reader", 42, "/entry/1", "/chapter/1")
	if err != nil {
		t.Fatal(err)
	}
	repeated, err := ChapterKeyV2("repo:v1:alpha", "org.example.reader", 42, "/entry/1", "/chapter/1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := ChapterKeyV2("repo:v1:alpha", "org.example.reader", 42, "/entry/1", "/chapter/2")
	if err != nil {
		t.Fatal(err)
	}
	otherRepository, err := ChapterKeyV2("repo:v1:beta", "org.example.reader", 42, "/entry/1", "/chapter/1")
	if err != nil {
		t.Fatal(err)
	}
	if first != repeated {
		t.Fatalf("same chapter identity encoded differently: %q != %q", first, repeated)
	}
	if first == source || first == second || first == otherRepository {
		t.Fatal("chapter key failed to include its type, chapter ID, or repository identity")
	}
	if !strings.HasPrefix(source, "moku:sync:v2:source:") || !strings.HasPrefix(first, "moku:sync:v2:chapter:") {
		t.Fatalf("unexpected V2 key prefixes: source=%q chapter=%q", source, first)
	}
}

func TestSourceKeyV2Validation(t *testing.T) {
	tests := []struct {
		name       string
		repository string
		pkg        string
		sourceID   int64
		externalID string
	}{
		{name: "empty repository", repository: " ", pkg: "reader", sourceID: 1, externalID: "entry"},
		{name: "empty package", repository: "repo", pkg: " ", sourceID: 1, externalID: "entry"},
		{name: "zero source ID", repository: "repo", pkg: "reader", sourceID: 0, externalID: "entry"},
		{name: "negative source ID", repository: "repo", pkg: "reader", sourceID: -1, externalID: "entry"},
		{name: "empty entry", repository: "repo", pkg: "reader", sourceID: 1, externalID: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := SourceKeyV2(test.repository, test.pkg, test.sourceID, test.externalID); err == nil {
				t.Fatal("invalid source identity unexpectedly produced a key")
			}
		})
	}
	if _, err := ChapterKeyV2("repo", "reader", 1, "entry", " "); err == nil {
		t.Fatal("empty chapter external ID unexpectedly produced a key")
	}
}

func TestSourceKeyV2DoesNotChangeLegacyV1Key(t *testing.T) {
	legacy := Key("org.example.reader", "/entry/1")
	if legacy != "org.example.reader\x1f/entry/1" {
		t.Fatalf("legacy V1 key changed: %q", legacy)
	}
	v2, err := SourceKeyV2("repo:v1:alpha", "org.example.reader", 42, "/entry/1")
	if err != nil {
		t.Fatal(err)
	}
	if v2 == legacy {
		t.Fatal("V2 identity reused the legacy V1 key")
	}
}
