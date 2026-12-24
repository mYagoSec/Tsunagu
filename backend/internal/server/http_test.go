package server

import (
	"database/sql"
	"testing"

	"tsunagu/backend/internal/db/sqlcgen"
	sandboxv1 "tsunagu/backend/internal/sandbox/gen/sandbox/v1"
)

func TestStartupExtensionLoadBatchUsesLocalRuntimeIDs(t *testing.T) {
	installed := []sqlcgen.Extension{
		{
			ID: 42, PackageName: "eu.example.shared", ContentType: "manga", Lang: "en",
			JarPath: sql.NullString{String: "/cache/ext-42.apk", Valid: true},
		},
		{
			ID: 91, PackageName: "eu.example.shared", ContentType: "manga", Lang: "pt",
			JarPath: sql.NullString{String: "/cache/ext-91.apk", Valid: true},
		},
		{
			ID: 105, PackageName: "eu.example.sideload", ContentType: "manga", Lang: "en",
		},
	}

	requests, byRuntimeID, sandboxOnly := startupExtensionLoadBatch(installed)
	if len(requests) != 2 {
		t.Fatalf("startup requests = %d, want 2", len(requests))
	}
	if got := []string{requests[0].GetExtensionId(), requests[1].GetExtensionId()}; got[0] != "ext-42" || got[1] != "ext-91" {
		t.Fatalf("startup runtime IDs = %v, want [ext-42 ext-91]", got)
	}
	if requests[0].GetJarPath() != "/cache/ext-42.apk" || requests[1].GetJarPath() != "/cache/ext-91.apk" {
		t.Fatalf("startup paths were not kept with their rows: %v / %v", requests[0].GetJarPath(), requests[1].GetJarPath())
	}
	if len(byRuntimeID) != 2 || byRuntimeID["ext-42"].ID != 42 || byRuntimeID["ext-91"].ID != 91 {
		t.Fatalf("runtime row lookup = %+v, want two independent rows", byRuntimeID)
	}
	if _, ok := byRuntimeID["eu.example.shared"]; ok {
		t.Fatal("startup lookup must not be keyed by the declared package name")
	}
	if sandboxOnly != 1 {
		t.Fatalf("sandbox-only extension count = %d, want 1", sandboxOnly)
	}
}

func TestStartupLoadedVariantsAreGroupedByRuntimeID(t *testing.T) {
	loaded := []*sandboxv1.Extension{
		{Id: "ext-42", Name: "eu.example.shared", SourceId: 1001},
		{Id: "ext-42", Name: "eu.example.shared", SourceId: 1002},
		{Id: "ext-91", Name: "eu.example.shared", SourceId: 2001},
		{Id: "eu.example.shared", Name: "eu.example.shared", SourceId: 9999},
		nil,
		{Id: "", SourceId: 3001},
	}

	grouped := groupStartupLoadedVariantsByRuntimeID(loaded)
	if len(grouped) != 3 {
		t.Fatalf("group count = %d, want 3 (including the legacy package-key response)", len(grouped))
	}
	if got := len(grouped["ext-42"]); got != 2 {
		t.Fatalf("ext-42 variants = %d, want 2", got)
	}
	if got := len(grouped["ext-91"]); got != 1 {
		t.Fatalf("ext-91 variants = %d, want 1", got)
	}
	if got := grouped["eu.example.shared"][0].GetSourceId(); got != 9999 {
		t.Fatalf("legacy response group was unexpectedly merged: source ID %d", got)
	}
}
