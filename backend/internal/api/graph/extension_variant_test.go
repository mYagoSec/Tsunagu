package graph

import (
	"testing"

	sandboxv1 "tsunagu/backend/internal/sandbox/gen/sandbox/v1"
	"tsunagu/backend/internal/db/sqlcgen"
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
	ext := sqlcgen.Extension{PackageName: "eu.example.reader", SourceID: 123}
	if got := runtimeExtensionID(ext); got != "eu.example.reader@123" {
		t.Fatalf("runtimeExtensionID = %q", got)
	}
	ext.SourceID = 0
	if got := runtimeExtensionID(ext); got != "eu.example.reader" {
		t.Fatalf("runtimeExtensionID compatibility value = %q", got)
	}
}

func TestGroupLoadedExtensionsByPackage(t *testing.T) {
	loaded := []*sandboxv1.Extension{
		{Id: "reader", SourceId: 123, Lang: "en"},
		{Id: "reader", SourceId: 456, Lang: "pt"},
		{Id: "other", SourceId: 789, Lang: "en"},
		{Id: "reader", SourceId: 0, Lang: "all"},
		nil,
		{Id: "", SourceId: 222, Lang: "fr"},
	}
	grouped := groupLoadedExtensionsByPackage(loaded)
	if got := len(grouped["reader"]); got != 2 {
		t.Fatalf("reader variants = %d, want 2", got)
	}
	if got := len(grouped["other"]); got != 1 {
		t.Fatalf("other variants = %d, want 1", got)
	}
	if _, ok := grouped[""]; ok {
		t.Fatal("empty package must not be grouped")
	}
}
