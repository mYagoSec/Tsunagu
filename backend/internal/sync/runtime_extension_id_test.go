package sync

import (
	"testing"

	"tsunagu/backend/internal/db/sqlcgen"
)

func TestSandboxExtensionIDUsesLocalRowIdentity(t *testing.T) {
	tests := []struct {
		name     string
		rowID    int64
		sourceID int64
		want     string
	}{
		{name: "default source", rowID: 42, want: "ext-42"},
		{name: "language variant", rowID: 42, sourceID: 123, want: "ext-42@123"},
		{name: "another repository with same package", rowID: 91, sourceID: 123, want: "ext-91@123"},
		{name: "invalid row", want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := sandboxExtensionID(test.rowID, test.sourceID); got != test.want {
				t.Fatalf("sandboxExtensionID() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestSandboxExtensionIDIsNotDerivedFromPackageName(t *testing.T) {
	first := sqlcgen.Extension{ID: 42, PackageName: "eu.example.shared", SourceID: 123}
	second := sqlcgen.Extension{ID: 91, PackageName: first.PackageName, SourceID: first.SourceID}
	firstID := sandboxExtensionID(first.ID, first.SourceID)
	secondID := sandboxExtensionID(second.ID, second.SourceID)
	if firstID == secondID || firstID != "ext-42@123" || secondID != "ext-91@123" {
		t.Fatalf("same APK package did not retain independent runtime IDs: %q / %q", firstID, secondID)
	}
}


func TestRuntimeExtensionIdentityPrefersPersistedUUIDAndKeepsLegacyFallback(t *testing.T) {
	const persisted = "8b24a6af-3d2e-4a43-8d2d-28f9b9b2edaa"
	extension := sqlcgen.Extension{ID: 42, PackageName: "eu.example.reader", RuntimeID: persisted}
	if got := RuntimeExtensionBaseID(extension); got != persisted { t.Fatalf("runtime base = %q, want %q", got, persisted) }
	if got := RuntimeExtensionIDForExtension(extension, 123); got != persisted+"@123" { t.Fatalf("runtime variant = %q, want UUID@123", got) }
	extension.RuntimeID = ""
	if got := RuntimeExtensionIDForExtension(extension, 123); got != "ext-42@123" { t.Fatalf("legacy fallback = %q, want ext-42@123", got) }
	extension.RuntimeID = "not-a-uuid"
	if got := RuntimeExtensionBaseID(extension); got != "" { t.Fatalf("invalid runtime ID should fail closed, got %q", got) }
}
