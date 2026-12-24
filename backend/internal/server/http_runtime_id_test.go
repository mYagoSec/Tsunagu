package server

import (
	"database/sql"
	"testing"

	"tsunagu/backend/internal/db/sqlcgen"
)

func TestStartupExtensionLoadBatchPrefersPersistedRuntimeIDs(t *testing.T) {
	const persisted = "8b24a6af-3d2e-4a43-8d2d-28f9b9b2edaa"
	installed := []sqlcgen.Extension{
		{ID: 42, RuntimeID: persisted, JarPath: sql.NullString{String: "/cache/a.apk", Valid: true}, ContentType: "manga", Lang: "en"},
		{ID: 91, JarPath: sql.NullString{String: "/cache/b.apk", Valid: true}, ContentType: "manga", Lang: "pt-br"},
		{ID: 105, RuntimeID: persisted, JarPath: sql.NullString{String: "", Valid: false}, ContentType: "manga"},
	}
	toLoad, byRuntimeID, sandboxOnly := startupExtensionLoadBatch(installed)
	if len(toLoad) != 2 { t.Fatalf("load batch size = %d, want 2", len(toLoad)) }
	if toLoad[0].GetExtensionId() != persisted { t.Fatalf("persisted startup ID = %q, want UUID", toLoad[0].GetExtensionId()) }
	if toLoad[1].GetExtensionId() != "ext-91" { t.Fatalf("legacy startup ID = %q, want ext-91", toLoad[1].GetExtensionId()) }
	if byRuntimeID[persisted].ID != 42 || byRuntimeID["ext-91"].ID != 91 { t.Fatalf("startup grouping = %#v", byRuntimeID) }
	if sandboxOnly != 1 { t.Fatalf("sandbox-only count = %d, want 1", sandboxOnly) }
}
