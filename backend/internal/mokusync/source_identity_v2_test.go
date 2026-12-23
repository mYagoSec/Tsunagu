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

func TestSourceIdentityV2UsesPersistedRepositorySnapshotAfterExtensionRemoval(t *testing.T) {
	n := newNode(t, "local", []int{0})
	n.exec(`UPDATE extensions SET source_id = 4242 WHERE id = 1`)
	mediaSourceID := mediaSourceIDForTitle(n, 0)
	repositoryKey, err := repository.RepositoryIdentityKey("https://example.com/index.json")
	if err != nil {
		t.Fatal(err)
	}
	n.exec(`UPDATE media_sources
		SET repository_key = ?, legacy_source_id = 4242,
		    extension_id = NULL, extension_removed_at = CURRENT_TIMESTAMP
		WHERE id = ?`, repositoryKey, mediaSourceID)

	identity, ok, err := sourceIdentityForMediaSourceV2(n.ctx, n.db, mediaSourceID)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("a detached source with a persisted repository snapshot should keep its V2 identity")
	}
	want := SourceIdentityV2{
		RepositoryKey: repositoryKey,
		PackageName:   "example.source",
		SourceID:      4242,
		ExternalID:    mediaExt(0),
	}
	if identity != want {
		t.Fatalf("detached source identity = %+v, want %+v", identity, want)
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

func TestSourceIdentityV2SeparatesSourcesByRepositoryURL(t *testing.T) {
	n := newNode(t, "local", []int{0})
	n.exec(`UPDATE extensions SET source_id = 4242 WHERE id = 1`)
	n.exec(`INSERT INTO repositories (id, index_url, name) VALUES (2, 'https://mirror.example/index.json', 'Mirror')`)
	n.exec(`INSERT INTO extensions
		(id, repository_id, package_name, name, version, content_type, lang, apk_url, installed, source_id)
		VALUES (2, 2, 'other.source', 'Other', '1', 'manga', 'en', 'other.apk', TRUE, 4242)`)
	n.exec(`INSERT INTO media_sources
		(media_id, kind, extension_id, extension_name, package_name, external_id, priority, legacy_source_id)
		VALUES (?, 'extension', 2, 'Other', 'other.source', ?, 1, 4242)`,
		n.mediaID(0), mediaExt(0))

	first, ok, err := sourceIdentityForMediaSourceV2(n.ctx, n.db, mediaSourceIDForTitle(n, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("first retained source did not resolve")
	}
	var secondRowID int64
	if err := n.db.QueryRowContext(n.ctx, `
		SELECT id FROM media_sources WHERE media_id = ? AND package_name = 'other.source'
	`, n.mediaID(0)).Scan(&secondRowID); err != nil {
		t.Fatal(err)
	}
	second, ok, err := sourceIdentityForMediaSourceV2(n.ctx, n.db, secondRowID)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("second retained source did not resolve")
	}
	if first.RepositoryKey == second.RepositoryKey {
		t.Fatalf("different repository URLs received the same key: %q", first.RepositoryKey)
	}
	firstKey, err := encodeSourceIdentityV2(first)
	if err != nil {
		t.Fatal(err)
	}
	secondKey, err := encodeSourceIdentityV2(second)
	if err != nil {
		t.Fatal(err)
	}
	if firstKey == secondKey {
		t.Fatalf("source identities from different repositories collided: %q", firstKey)
	}
	if first.SourceID != second.SourceID || first.ExternalID != second.ExternalID {
		t.Fatalf("fixture should share source ID and external ID: first=%+v second=%+v", first, second)
	}
}
