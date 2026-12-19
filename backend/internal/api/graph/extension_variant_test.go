package graph

import (
	"database/sql"
	"testing"

	"tsunagu/backend/internal/api/graph/model"
	"tsunagu/backend/internal/db/sqlcgen"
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

func TestHasPersistedExtensionVariants(t *testing.T) {
	tests := []struct {
		name        string
		variants    []sqlcgen.ExtensionSourceVariant
		extensionID int64
		want        bool
	}{
		{
			name: "current extension has a source variant",
			variants: []sqlcgen.ExtensionSourceVariant{{
				ExtensionID: sql.NullInt64{Int64: 42, Valid: true},
				SourceID:    123,
			}},
			extensionID: 42,
			want:        true,
		},
		{
			name: "variant belongs to a previous uninstalled extension",
			variants: []sqlcgen.ExtensionSourceVariant{{
				ExtensionID: sql.NullInt64{},
				SourceID:    123,
			}},
			extensionID: 42,
			want:        false,
		},
		{
			name: "source ID is invalid",
			variants: []sqlcgen.ExtensionSourceVariant{{
				ExtensionID: sql.NullInt64{Int64: 42, Valid: true},
				SourceID:    0,
			}},
			extensionID: 42,
			want:        false,
		},
		{
			name: "variant belongs to another extension",
			variants: []sqlcgen.ExtensionSourceVariant{{
				ExtensionID: sql.NullInt64{Int64: 7, Valid: true},
				SourceID:    123,
			}},
			extensionID: 42,
			want:        false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasPersistedExtensionVariants(tt.variants, tt.extensionID); got != tt.want {
				t.Fatalf("hasPersistedExtensionVariants() = %t, want %t", got, tt.want)
			}
		})
	}
}
