package graph

import (
	"database/sql"
	"testing"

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

func TestHasInstalledSourceVariant(t *testing.T) {
	tests := []struct {
		name         string
		variants     []sqlcgen.ExtensionSourceVariant
		extensionID  int64
		want         bool
	}{
		{
			name: "current installed variant",
			variants: []sqlcgen.ExtensionSourceVariant{{
				SourceID: 123,
				ExtensionID: sql.NullInt64{Int64: 42, Valid: true},
			}},
			extensionID: 42,
			want: true,
		},
		{
			name: "variant belongs to another extension",
			variants: []sqlcgen.ExtensionSourceVariant{{
				SourceID: 123,
				ExtensionID: sql.NullInt64{Int64: 7, Valid: true},
			}},
			extensionID: 42,
			want: false,
		},
		{
			name: "zero source id",
			variants: []sqlcgen.ExtensionSourceVariant{{
				SourceID: 0,
				ExtensionID: sql.NullInt64{Int64: 42, Valid: true},
			}},
			extensionID: 42,
			want: false,
		},
		{
			name: "unavailable variant",
			variants: []sqlcgen.ExtensionSourceVariant{{
				SourceID: 123,
				ExtensionID: sql.NullInt64{},
			}},
			extensionID: 42,
			want: false,
		},
		{
			name: "empty catalog",
			variants: nil,
			extensionID: 42,
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasInstalledSourceVariant(tt.variants, tt.extensionID); got != tt.want {
				t.Fatalf("hasInstalledSourceVariant() = %t, want %t", got, tt.want)
			}
		})
	}
}
