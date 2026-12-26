package graph

import (
	"testing"

	"tsunagu/backend/internal/db/sqlcgen"
)

func TestRuntimeExtensionIDUsesLocalRowIdentity(t *testing.T) {
	tests := []struct {
		name string
		ext  sqlcgen.Extension
		want string
	}{
		{name: "default source", ext: sqlcgen.Extension{ID: 42, PackageName: "eu.example.shared"}, want: "ext-42"},
		{name: "language variant", ext: sqlcgen.Extension{ID: 42, PackageName: "eu.example.shared", SourceID: 1234}, want: "ext-42@1234"},
		{name: "same package from another repository", ext: sqlcgen.Extension{ID: 91, PackageName: "eu.example.shared", SourceID: 1234}, want: "ext-91@1234"},
		{name: "unsaved row", ext: sqlcgen.Extension{PackageName: "eu.example.shared"}, want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := runtimeExtensionID(test.ext); got != test.want {
				t.Fatalf("runtimeExtensionID() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestRuntimeExtensionBaseIDIgnoresVariant(t *testing.T) {
	ext := sqlcgen.Extension{ID: 42, PackageName: "eu.example.shared", SourceID: 1234}
	if got := runtimeExtensionBaseID(ext); got != "ext-42" {
		t.Fatalf("runtimeExtensionBaseID() = %q, want ext-42", got)
	}
}


func TestRuntimeExtensionIDPrefersPersistedUUIDWithoutChangingGraphQLIDs(t *testing.T) {
	const persisted = "8b24a6af-3d2e-4a43-8d2d-28f9b9b2edaa"
	ext := sqlcgen.Extension{ID: 42, RuntimeID: persisted, SourceID: 1234}
	if got := runtimeExtensionBaseID(ext); got != persisted { t.Fatalf("runtime base = %q, want UUID", got) }
	if got := runtimeExtensionID(ext); got != persisted+"@1234" { t.Fatalf("runtime variant = %q, want UUID@1234", got) }
	if got := graphExtensionVariantID(ext, 1234); got != "42" { t.Fatalf("public preferred ID = %q, want 42", got) }
	if got := graphExtensionVariantID(ext, 456); got != "42@456" { t.Fatalf("public variant ID = %q, want 42@456", got) }
}
