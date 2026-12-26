package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/repository"
)

func openRepositoryScopedSourceIdentityDB(t *testing.T) (*sql.DB, *sqlcgen.Queries, string, string) {
	t.Helper()
	conn, err := OpenRaw(filepath.Join(t.TempDir(), "repository-scoped-source.db"))
	if err != nil { t.Fatal(err) }
	t.Cleanup(func() { _ = conn.Close() })
	conn.SetMaxOpenConns(1)
	for _, statement := range []string{
		`CREATE TABLE repositories (id INTEGER PRIMARY KEY, index_url TEXT NOT NULL, repository_key TEXT)`,
		`CREATE TABLE extensions (id INTEGER PRIMARY KEY, repository_id INTEGER NOT NULL, package_name TEXT NOT NULL, apk_url TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE extension_source_variants (
			package_name TEXT NOT NULL, source_id INTEGER NOT NULL, extension_id INTEGER,
			repository_key TEXT, name TEXT NOT NULL DEFAULT '', lang TEXT NOT NULL DEFAULT 'all',
			icon_url TEXT, content_type TEXT NOT NULL DEFAULT 'manga', supports_latest BOOLEAN NOT NULL DEFAULT TRUE,
			base_url TEXT NOT NULL DEFAULT '', is_preferred BOOLEAN NOT NULL DEFAULT FALSE,
			available BOOLEAN NOT NULL DEFAULT TRUE, updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY(repository_key, package_name, source_id)
		)`,
		`CREATE UNIQUE INDEX idx_extension_source_variants_unknown_identity
			ON extension_source_variants(package_name, source_id) WHERE repository_key IS NULL`,
		`CREATE TABLE media_sources (
			id INTEGER PRIMARY KEY, media_id INTEGER NOT NULL, kind TEXT NOT NULL, extension_id INTEGER,
			extension_name TEXT NOT NULL DEFAULT '', package_name TEXT NOT NULL DEFAULT '',
			external_id TEXT NOT NULL, title TEXT NOT NULL, cover_url TEXT, description TEXT, status TEXT,
			author TEXT, artist TEXT, priority INTEGER NOT NULL DEFAULT 0,
			added_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP, chapters_synced_at TIMESTAMP,
			extension_removed_at TIMESTAMP, legacy_source_id INTEGER, repository_key TEXT
		)`,
	} {
		if _, err := conn.Exec(statement); err != nil { t.Fatalf("create synthetic schema: %v\n%s", err, statement) }
	}
	keyA, err := repository.RepositoryIdentityKey("https://repo-a.example/index.json")
	if err != nil { t.Fatal(err) }
	keyB, err := repository.RepositoryIdentityKey("https://repo-b.example/index.json")
	if err != nil { t.Fatal(err) }
	if _, err := conn.Exec(`INSERT INTO repositories (id, index_url, repository_key)
		VALUES (1, 'https://repo-a.example/index.json', ?), (2, 'https://repo-b.example/index.json', ?)`, keyA, keyB); err != nil { t.Fatal(err) }
	if _, err := conn.Exec(`INSERT INTO extensions (id, repository_id, package_name, apk_url)
		VALUES (10, 1, 'org.example.shared', 'a.apk'), (20, 2, 'org.example.shared', 'b.apk'),
		       (30, 1, 'org.example.unique', 'unique.apk')`); err != nil { t.Fatal(err) }
	return conn, sqlcgen.New(conn), keyA, keyB
}

func sourceIdentityScalar[T any](t *testing.T, db *sql.DB, query string, args ...any) T {
	t.Helper()
	var value T
	if err := db.QueryRow(query, args...).Scan(&value); err != nil { t.Fatalf("query %q: %v", query, err) }
	return value
}

func TestRepositoryScopedVariantUpsertKeepsDuplicatePackagesIndependent(t *testing.T) {
	ctx := context.Background()
	conn, q, keyA, keyB := openRepositoryScopedSourceIdentityDB(t)
	for _, test := range []struct { extensionID int64; wantKey, name string }{
		{10, keyA, "Repository A variant"}, {20, keyB, "Repository B variant"},
	} {
		if err := q.UpsertExtensionSourceVariant(ctx, sqlcgen.ExtensionSourceVariant{
			PackageName: "org.example.shared", SourceID: 77,
			ExtensionID: sql.NullInt64{Int64:test.extensionID, Valid:true},
			Name:test.name, Lang:"en", ContentType:"manga", IsPreferred:true,
		}); err != nil { t.Fatalf("upsert extension %d: %v",test.extensionID,err) }
		got, err := q.GetExtensionSourceVariantByExtensionID(ctx,test.extensionID,77)
		if err != nil || got.Name!=test.name || !got.RepositoryKey.Valid || got.RepositoryKey.String!=test.wantKey {
			t.Fatalf("variant for extension %d = %+v, %v",test.extensionID,got,err)
		}
	}
	if count:=sourceIdentityScalar[int](t,conn,`SELECT COUNT(*) FROM extension_source_variants WHERE package_name='org.example.shared' AND source_id=77`); count!=2 {
		t.Fatalf("duplicate package variants = %d, want 2",count)
	}
	if err:=q.UpsertExtensionSourceVariant(ctx,sqlcgen.ExtensionSourceVariant{
		PackageName:"org.example.shared",SourceID:77,ExtensionID:sql.NullInt64{Int64:10,Valid:true},
		Name:"Repository A refreshed",Lang:"pt-BR",ContentType:"manga",
	}); err!=nil { t.Fatal(err) }
	rowA,err:=q.GetExtensionSourceVariantByExtensionID(ctx,10,77)
	if err!=nil||rowA.Name!="Repository A refreshed"||rowA.Lang!="pt-BR" { t.Fatalf("A refresh = %+v, %v",rowA,err) }
	rowB,err:=q.GetExtensionSourceVariantByExtensionID(ctx,20,77)
	if err!=nil||rowB.Name!="Repository B variant"||rowB.Lang!="en" { t.Fatalf("A refresh touched B: %+v, %v",rowB,err) }

	if err:=q.MarkExtensionSourceVariantsUnavailableByExtensionID(ctx,10); err!=nil { t.Fatal(err) }
	rowA,err=q.GetExtensionSourceVariantByExtensionID(ctx,10,77)
	if err!=nil||rowA.IsPreferred { t.Fatalf("A availability update = %+v, %v",rowA,err) }
	rowB,err=q.GetExtensionSourceVariantByExtensionID(ctx,20,77)
	if err!=nil||!rowB.IsPreferred { t.Fatalf("A availability update changed B: %+v, %v",rowB,err) }
	listA,err:=q.ListExtensionSourceVariants(ctx,10)
	if err!=nil||len(listA)!=1||listA[0].RepositoryKey.String!=keyA { t.Fatalf("list A = %+v, %v",listA,err) }
	listB,err:=q.ListExtensionSourceVariants(ctx,20)
	if err!=nil||len(listB)!=1||listB[0].RepositoryKey.String!=keyB { t.Fatalf("list B = %+v, %v",listB,err) }
}

func TestRepositoryScopedVariantUnknownProvenanceIsOnlyClaimedWhenUnique(t *testing.T) {
	ctx:=context.Background()
	conn,q,keyA,_:=openRepositoryScopedSourceIdentityDB(t)
	if err:=q.UpsertExtensionSourceVariant(ctx,sqlcgen.ExtensionSourceVariant{
		PackageName:"org.example.unique",SourceID:88,Name:"Unknown owner",Lang:"en",ContentType:"manga",
	});err!=nil { t.Fatal(err) }
	if err:=q.UpsertExtensionSourceVariant(ctx,sqlcgen.ExtensionSourceVariant{
		PackageName:"org.example.unique",SourceID:88,ExtensionID:sql.NullInt64{Int64:30,Valid:true},
		Name:"Unique owner",Lang:"pt-BR",ContentType:"manga",
	});err!=nil { t.Fatalf("claim unique row: %v",err) }
	count:=sourceIdentityScalar[int](t,conn,`SELECT COUNT(*) FROM extension_source_variants WHERE package_name='org.example.unique' AND source_id=88`)
	key:=sourceIdentityScalar[string](t,conn,`SELECT repository_key FROM extension_source_variants WHERE package_name='org.example.unique' AND source_id=88`)
	owner:=sourceIdentityScalar[sql.NullInt64](t,conn,`SELECT extension_id FROM extension_source_variants WHERE package_name='org.example.unique' AND source_id=88`)
	if count!=1||key!=keyA||!owner.Valid||owner.Int64!=30 { t.Fatalf("unique reconciliation: rows=%d key=%q owner=%+v",count,key,owner) }

	// A shared package's unknown row stays detached while the known repository gets
	// its own row; the two identities must not be collapsed.
	if err:=q.UpsertExtensionSourceVariant(ctx,sqlcgen.ExtensionSourceVariant{
		PackageName:"org.example.shared",SourceID:90,Name:"Unknown shared",Lang:"en",ContentType:"manga",
	});err!=nil { t.Fatal(err) }
	if err:=q.UpsertExtensionSourceVariant(ctx,sqlcgen.ExtensionSourceVariant{
		PackageName:"org.example.shared",SourceID:90,ExtensionID:sql.NullInt64{Int64:10,Valid:true},
		Name:"Known A",Lang:"pt-BR",ContentType:"manga",
	});err!=nil { t.Fatalf("insert known A beside unknown: %v",err) }
	sharedCount:=sourceIdentityScalar[int](t,conn,`SELECT COUNT(*) FROM extension_source_variants WHERE package_name='org.example.shared' AND source_id=90`)
	unknownOwner:=sourceIdentityScalar[sql.NullInt64](t,conn,`SELECT extension_id FROM extension_source_variants WHERE package_name='org.example.shared' AND source_id=90 AND repository_key IS NULL`)
	if sharedCount!=2||unknownOwner.Valid { t.Fatalf("ambiguous unknown variant was claimed: rows=%d owner=%+v",sharedCount,unknownOwner) }
}

func TestRepositoryScopedUnknownVariantCannotBeTakenOverByAnotherOwner(t *testing.T) {
	ctx:=context.Background()
	conn,q,_,_:=openRepositoryScopedSourceIdentityDB(t)
	if _,err:=conn.Exec(`INSERT INTO repositories (id,index_url,repository_key) VALUES
		(3,'local:sideload','sideload:v1'),(4,'local:sideload','sideload:v1')`);err!=nil { t.Fatal(err) }
	if _,err:=conn.Exec(`INSERT INTO extensions (id,repository_id,package_name,apk_url) VALUES
		(40,3,'org.example.moved','remote-a.apk'),(41,4,'org.example.moved','remote-b.apk')`);err!=nil { t.Fatal(err) }
	if err:=q.UpsertExtensionSourceVariant(ctx,sqlcgen.ExtensionSourceVariant{
		PackageName:"org.example.moved",SourceID:99,ExtensionID:sql.NullInt64{Int64:40,Valid:true},
		Name:"Moved A",Lang:"en",ContentType:"manga",
	});err!=nil { t.Fatalf("insert first unknown sideload variant: %v",err) }
	if err:=q.UpsertExtensionSourceVariant(ctx,sqlcgen.ExtensionSourceVariant{
		PackageName:"org.example.moved",SourceID:99,ExtensionID:sql.NullInt64{Int64:41,Valid:true},
		Name:"Moved B",Lang:"en",ContentType:"manga",
	});!errors.Is(err,sqlcgen.ErrExtensionSourceVariantProvenanceMismatch) { t.Fatalf("second owner took over variant: %v",err) }
	if count:=sourceIdentityScalar[int](t,conn,`SELECT COUNT(*) FROM extension_source_variants WHERE package_name='org.example.moved' AND source_id=99 AND repository_key IS NULL`);count!=1 {
		t.Fatalf("unknown variants = %d, want one",count)
	}
}

func TestMediaSourceFallbackUsesExactRepositoryProvenance(t *testing.T) {
	ctx:=context.Background()
	conn,q,keyA,keyB:=openRepositoryScopedSourceIdentityDB(t)
	_,err:=conn.Exec(`INSERT INTO media_sources
		(id,media_id,kind,extension_id,extension_name,package_name,external_id,title,priority,legacy_source_id,repository_key)
		VALUES
		(100,1,'extension',NULL,'Shared A','org.example.shared','/same','Title A',0,77,?),
		(101,2,'extension',NULL,'Shared B','org.example.shared','/same','Title B',0,77,?),
		(102,3,'extension',NULL,'Unknown shared','org.example.shared','/unknown','Unknown',0,77,NULL),
		(103,4,'extension',NULL,'Unique legacy','org.example.unique','/unique','Unique',0,88,NULL)`,keyA,keyB)
	if err!=nil { t.Fatal(err) }
	sourceA,err:=q.GetMediaSourceByExtensionIdentity(ctx,sqlcgen.GetMediaSourceByExtensionIdentityParams{ExtensionID:10,ExternalID:"/same",LegacySourceID:77})
	if err!=nil||sourceA.ID!=100 { t.Fatalf("A fallback = %+v, %v",sourceA,err) }
	sourceB,err:=q.GetMediaSourceByExtensionIdentity(ctx,sqlcgen.GetMediaSourceByExtensionIdentityParams{ExtensionID:20,ExternalID:"/same",LegacySourceID:77})
	if err!=nil||sourceB.ID!=101 { t.Fatalf("B fallback = %+v, %v",sourceB,err) }
	if _,err:=q.GetMediaSourceByExtensionIdentity(ctx,sqlcgen.GetMediaSourceByExtensionIdentityParams{ExtensionID:10,ExternalID:"/unknown",LegacySourceID:77});!errors.Is(err,sql.ErrNoRows) {
		t.Fatalf("ambiguous unknown provenance was attached: %v",err)
	}
	unique,err:=q.GetMediaSourceByExtensionIdentity(ctx,sqlcgen.GetMediaSourceByExtensionIdentityParams{ExtensionID:30,ExternalID:"/unique",LegacySourceID:88})
	if err!=nil||unique.ID!=103 { t.Fatalf("unique fallback = %+v, %v",unique,err) }
	if _,err:=q.GetMediaSourceByExtensionIdentity(ctx,sqlcgen.GetMediaSourceByExtensionIdentityParams{ExtensionID:20,ExternalID:"/same",LegacySourceID:99});!errors.Is(err,sql.ErrNoRows) {
		t.Fatalf("wrong source ID matched: %v",err)
	}
}

func TestGetMediaByExtensionIDRejectsForeignRepositorySource(t *testing.T) {
	ctx := context.Background()
	conn, q, keyA, keyB := openRepositoryScopedSourceIdentityDB(t)

	_, err := conn.Exec(`CREATE TABLE media (
		id INTEGER PRIMARY KEY,
		extension_id INTEGER,
		extension_name TEXT NOT NULL DEFAULT '',
		external_id TEXT NOT NULL DEFAULT '',
		content_type TEXT NOT NULL DEFAULT '',
		title TEXT NOT NULL DEFAULT '',
		cover_path TEXT,
		cover_local_path TEXT,
		description TEXT,
		status TEXT,
		author TEXT,
		artist TEXT,
		extension_removed_at TIMESTAMP,
		added_at TIMESTAMP,
		last_viewed_at TIMESTAMP,
		details_fetched_at TIMESTAMP,
		updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		chapters_synced_at TIMESTAMP,
		cover_override TEXT,
		content_block_rank REAL NOT NULL DEFAULT 0,
		metadata_search_failed_at TIMESTAMP,
		chapters_checked_at TIMESTAMP,
		sync_key TEXT
	)`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO media (id) VALUES (1), (2)`); err != nil {
		t.Fatal(err)
	}
	// Both rows have the same package, extension ID, external ID and legacy source ID.
	// The first row has repository B's provenance even though extension 10 belongs to A.
	// Without the repository join, its lower priority would make it shadow the valid row.
	_, err = conn.Exec(`INSERT INTO media_sources
		(id, media_id, kind, extension_id, extension_name, package_name, external_id, title, priority, legacy_source_id, repository_key)
		VALUES
		(100, 1, 'extension', 10, 'Foreign source', 'org.example.shared', '/same', 'Foreign result', 0, 77, ?),
		(101, 2, 'extension', 10, 'Owned source', 'org.example.shared', '/same', 'Owned result', 1, 77, ?)`,
		keyB, keyA)
	if err != nil {
		t.Fatal(err)
	}

	media, err := q.GetMediaByExtensionID(ctx, sqlcgen.GetMediaByExtensionIDParams{
		ExtensionID: 10, ExternalID: "/same", LegacySourceID: 77,
	})
	if err != nil {
		t.Fatalf("get media by extension identity: %v", err)
	}
	if media.ID != 2 {
		t.Fatalf("resolved media ID = %d, want 2 (the row owned by repository A)", media.ID)
	}
}
