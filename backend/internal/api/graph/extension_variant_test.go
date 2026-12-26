package graph

import (
	"testing"

	"tsunagu/backend/internal/api/graph/model"
	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/sandbox"
	sandboxv1 "tsunagu/backend/internal/sandbox/gen/sandbox/v1"
)

func TestParseExtensionVariantID(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		wantExt   int64
		wantSrc   int64
		wantValid bool
	}{
		{name: "language variant", value: "42@123456", wantExt: 42, wantSrc: 123456, wantValid: true},
		{name: "plain numeric extension", value: "42"},
		{name: "package name", value: "eu.kanade.tachiyomi.extension.pt.reader"},
		{name: "missing source", value: "42@"},
		{name: "missing extension", value: "@123"},
		{name: "zero extension", value: "0@123"},
		{name: "zero source", value: "42@0"},
		{name: "non-numeric source", value: "42@pt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotExt, gotSrc, gotValid := parseExtensionVariantID(tt.value)
			if gotExt != tt.wantExt || gotSrc != tt.wantSrc || gotValid != tt.wantValid {
				t.Fatalf("parseExtensionVariantID(%q) = (%d, %d, %t), want (%d, %d, %t)",
					tt.value, gotExt, gotSrc, gotValid, tt.wantExt, tt.wantSrc, tt.wantValid)
			}
		})
	}
}

func TestGraphExtensionVariantID(t *testing.T) {
	ext := sqlcgen.Extension{ID: 42, SourceID: 123, PackageName: "eu.example.reader"}
	if got := graphExtensionVariantID(ext, 123); got != "42" {
		t.Fatalf("preferred variant must retain the legacy numeric ID, got %q", got)
	}
	if got := graphExtensionVariantID(ext, 456); got != "42@456" {
		t.Fatalf("non-preferred variant ID = %q", got)
	}
	ext.SourceID = 0
	if got := graphExtensionVariantID(ext, 456); got != "42@456" {
		t.Fatalf("variant ID with no preferred source = %q", got)
	}
}

func TestRuntimeExtensionID(t *testing.T) {
	ext := sqlcgen.Extension{ID: 42, PackageName: "eu.example.reader", SourceID: 123}
	if got := runtimeExtensionID(ext); got != "ext-42@123" {
		t.Fatalf("runtimeExtensionID = %q, want ext-42@123", got)
	}
	ext.SourceID = 0
	if got := runtimeExtensionID(ext); got != "ext-42" {
		t.Fatalf("runtimeExtensionID base value = %q, want ext-42", got)
	}
	other := sqlcgen.Extension{ID: 91, PackageName: ext.PackageName, SourceID: 123}
	if got := runtimeExtensionID(other); got != "ext-91@123" {
		t.Fatalf("same package from another local row = %q, want ext-91@123", got)
	}
}

func TestContainsLoadedExtension(t *testing.T) {
	loaded := &sandboxv1.ExtensionList{Extensions: []*sandboxv1.Extension{
		{Id: "ext-42", SourceId: 123, Lang: "en"},
		{Id: "ext-42", SourceId: 0, Lang: "all"},
		{Id: "ext-91", SourceId: 789, Lang: "en"},
		{Id: "novel-pt", SourceId: 0, Lang: "pt-br", ContentType: sandboxv1.ContentType_NOVEL},
		{Id: "manga-empty", SourceId: 0, Lang: "en", ContentType: sandboxv1.ContentType_MANGA},
		{Id: "anime-empty", SourceId: 0, Lang: "en", ContentType: sandboxv1.ContentType_ANIME},
		nil,
	}}
	if !sandbox.ContainsLoadedExtension(loaded, "ext-42") {
		t.Fatal("ext-42 with a valid source variant should be considered loaded")
	}
	if sandbox.ContainsLoadedExtension(loaded, "ext-42@0") {
		t.Fatal("invalid source suffix must not match a loaded extension")
	}
	if sandbox.ContainsLoadedExtension(loaded, "ext-99") {
		t.Fatal("unknown runtime ID must not be considered loaded")
	}
	if !sandbox.ContainsLoadedExtension(loaded, "novel-pt") {
		t.Fatal("NOVEL sourceId=0 must be considered loaded")
	}
	if sandbox.ContainsLoadedExtension(loaded, "manga-empty") {
		t.Fatal("MANGA sourceId=0 must not be considered loaded")
	}
	if sandbox.ContainsLoadedExtension(loaded, "anime-empty") {
		t.Fatal("ANIME sourceId=0 must not be considered loaded")
	}
	if sandbox.ContainsLoadedExtension(nil, "ext-42") {
		t.Fatal("nil response must not be considered loaded")
	}
}

func TestApplySearchSourceIdentityPreservesExactLanguageVariant(t *testing.T) {
	tests := []struct {
		name           string
		extensionID    string
		wantExtensionID string
	}{
		{name: "preferred extension ID", extensionID: "42", wantExtensionID: "42"},
		{name: "non-preferred language variant", extensionID: "42@456", wantExtensionID: "42@456"},
		{name: "legacy package name caller", extensionID: "eu.example.reader", wantExtensionID: "eu.example.reader"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := sqlcgen.MediaSource{ExternalID: "/work/123"}
			media := &model.Media{
				ExtensionName: "Old source",
				ExternalID:    "/old/work",
			}

			applySearchSourceIdentity(media, tt.extensionID, "Reader", source)

			if media.ExtensionID == nil || *media.ExtensionID != tt.wantExtensionID {
				t.Fatalf("extensionId = %v, want %q", media.ExtensionID, tt.wantExtensionID)
			}
			if media.ExtensionName != "Reader" {
				t.Fatalf("extensionName = %q, want Reader", media.ExtensionName)
			}
			if media.ExternalID != "/work/123" {
				t.Fatalf("externalId = %q, want /work/123", media.ExternalID)
			}
		})
	}
}
