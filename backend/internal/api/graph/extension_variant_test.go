package graph

import (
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
