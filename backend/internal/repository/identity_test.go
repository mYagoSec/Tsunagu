package repository

import (
	"strings"
	"testing"
)

func TestRepositoryIdentityKeyCanonicalizesAuthority(t *testing.T) {
	first, err := RepositoryIdentityKey(" HTTPS://reader:secret@EXAMPLE.COM:443/index.min.json?token=abc#section ")
	if err != nil {
		t.Fatal(err)
	}
	second, err := RepositoryIdentityKey("https://example.com/index.min.json?token=abc")
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("equivalent URLs produced different identities: %q != %q", first, second)
	}
	if !strings.HasPrefix(first, "repo:v1:") || len(first) != len("repo:v1:")+64 {
		t.Fatalf("unexpected repository identity format: %q", first)
	}
}

func TestRepositoryIdentityKeyPreservesIndexPathAndQuery(t *testing.T) {
	base, err := RepositoryIdentityKey("https://example.com/index.min.json?token=one")
	if err != nil {
		t.Fatal(err)
	}
	for _, distinct := range []string{
		"https://example.com/mirror/index.min.json?token=one",
		"https://example.com/index.min.json/?token=one",
		"https://example.com/index.min.json?token=two",
	} {
		got, err := RepositoryIdentityKey(distinct)
		if err != nil {
			t.Fatalf("%q: %v", distinct, err)
		}
		if got == base {
			t.Errorf("distinct index URL %q received the same repository identity", distinct)
		}
	}
}

func TestRepositoryIdentityKeyRejectsInvalidURLs(t *testing.T) {
	for _, input := range []string{
		"",
		"   ",
		"/relative/index.json",
		"file:///tmp/index.json",
		"ftp://example.com/index.json",
		"https:///index.json",
	} {
		if got, err := RepositoryIdentityKey(input); err == nil {
			t.Errorf("RepositoryIdentityKey(%q) = %q, want an error", input, got)
		}
	}
}

func TestSideloadRepositoryKeyIsExplicitNamespace(t *testing.T) {
	if SideloadRepositoryKey != "local:sideload:v1" {
		t.Fatalf("unexpected sideload identity: %q", SideloadRepositoryKey)
	}
}
