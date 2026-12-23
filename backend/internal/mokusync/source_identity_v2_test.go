package mokusync

import (
	"testing"

	"tsunagu/backend/internal/repository"
)

func mediaSourceIDForTitle(n *node, title int) int64 {
	n.t.Helper()
	var id int64
	if err := n.db.QueryRowContext(n.ctx, `
		SELECT s.id
		FROM media_sources s
		JOIN media m ON m.id = s.media_id
		WHERE m.external_id = ? AND s.kind = 'extension'
		ORDER BY s.priority, s.id
		LIMIT 1
	`, mediaExt(title)).Scan(&id); err != nil {
		n.t.Fatal(err)
	}
	return id
}

func TestSourceIdentityV2UsesRetainedExtensionRepositoryLink(t *testing.T) {
	n := newNode(t, "local", []int{0})
	n.exec(`UPDATE extensions SET source_id = 4242 WHERE id = 1`)

	identity, ok, err := sourceIdentityForMediaSourceV2(n.ctx, n.db, mediaSourceIDForTitle(n, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("a source with a retained extension and repository link should have a v2 identity")
	}
	repositoryKey, err := repository.RepositoryIdentityKey("https://example.com/index.json")
	if err != nil {
		t.Fatal(err)
	}
	want := SourceIdentityV2{
		RepositoryKey: repositoryKey,
		PackageName:   "example.source",
		SourceID:      4242,
		ExternalID:    mediaExt(0),
	}
	if identity != want {
		t.Fatalf("source identity = %+v, want %+v", identity, want)
	}
}

func TestSourceIdentityV2DoesNotGuessPackageLessImportedSource(t *testing.T) {
	n := newNode(t, "local", []int{0})
	mediaID := n.mediaID(0)
	n.exec(`INSERT INTO media_sources
		(media_id, kind, extension_name, package_name, external_id, legacy_source_id, priority, extension_removed_at)
		VALUES (?, 'extension', 'Unavailable old source', '', '/old/entry', 4242, 1, CURRENT_TIMESTAMP)`,
		mediaID)

	var sourceRowID int64
	if err := n.db.QueryRowContext(n.ctx, `
		SELECT id FROM media_sources
		WHERE media_id = ? AND package_name = '' AND external_id = '/old/entry'
	`, mediaID).Scan(&sourceRowID); err != nil {
		t.Fatal(err)
	}
	if identity, ok, err := sourceIdentityForMediaSourceV2(n.ctx, n.db, sourceRowID); err != nil {
		t.Fatal(err)
	} else if ok || identity != (SourceIdentityV2{}) {
		t.Fatalf("package-less source was assigned repository provenance: %+v, ok=%v", identity, ok)
	}
}

func TestSourceIdentityV2DoesNotMistakeRepositoryExtensionMovedToSideload(t *testing.T) {
	n := newNode(t, "local", []int{0})
	n.exec(`INSERT INTO repositories (index_url, name) VALUES ('local:sideload', 'Sideloaded')`)
	n.exec(`UPDATE extensions SET repository_id = 2 WHERE id = 1`)

	if identity, ok, err := sourceIdentityForMediaSourceV2(n.ctx, n.db, mediaSourceIDForTitle(n, 0)); err != nil {
		t.Fatal(err)
	} else if ok || identity != (SourceIdentityV2{}) {
		t.Fatalf("repository origin moved to sideload was incorrectly reclassified: %+v, ok=%v", identity, ok)
	}
}

func TestSourceIdentityV2RecognizesExplicitSideloadNamespace(t *testing.T) {
	n := newNode(t, "local", []int{0})
	n.exec(`INSERT INTO repositories (index_url, name) VALUES ('local:sideload', 'Sideloaded')`)
	n.exec(`UPDATE extensions SET repository_id = 2, apk_url = '' WHERE id = 1`)
	n.exec(`UPDATE extensions SET source_id = 77 WHERE id = 1`)

	identity, ok, err := sourceIdentityForMediaSourceV2(n.ctx, n.db, mediaSourceIDForTitle(n, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("an explicit sideload extension should resolve in the sideload namespace")
	}
	want := SourceIdentityV2{
		RepositoryKey: repository.SideloadRepositoryKey,
		PackageName:   "example.source",
		SourceID:      77,
		ExternalID:    mediaExt(0),
	}
	if identity != want {
		t.Fatalf("sideload identity = %+v, want %+v", identity, want)
	}
}

func TestSourceIdentityV2DoesNotInferRepositoryFromDetachedPackageAndSourceID(t *testing.T) {
	n := newNode(t, "local", []int{0})
	mediaID := n.mediaID(0)
	n.exec(`INSERT INTO media_sources
		(media_id, kind, extension_name, package_name, external_id, legacy_source_id, priority, extension_removed_at)
		VALUES (?, 'extension', 'Known package but detached', 'example.source', '/detached/entry', 4242, 1, CURRENT_TIMESTAMP)`,
		mediaID)

	var sourceRowID int64
	if err := n.db.QueryRowContext(n.ctx, `
		SELECT id FROM media_sources
		WHERE media_id = ? AND package_name = 'example.source' AND external_id = '/detached/entry'
	`, mediaID).Scan(&sourceRowID); err != nil {
		t.Fatal(err)
	}
	if identity, ok, err := sourceIdentityForMediaSourceV2(n.ctx, n.db, sourceRowID); err != nil {
		t.Fatal(err)
	} else if ok || identity != (SourceIdentityV2{}) {
		t.Fatalf("detached source was assigned a repository by package/Source ID alone: %+v, ok=%v", identity, ok)
	}
}
