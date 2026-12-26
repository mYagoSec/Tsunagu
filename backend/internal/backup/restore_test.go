package backup

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tdb "tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/dbtest"
	"tsunagu/backend/internal/mokusync"
	"tsunagu/backend/internal/repository"
)

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func scalar[T any](t *testing.T, db *sql.DB, q string, args ...any) T {
	t.Helper()
	var v T
	if err := db.QueryRow(q, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return v
}

// pcDatabase builds a desktop-like server: two extensions, a library, downloads, Windows paths, a sync identity.
func pcDatabase(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "pc.db")
	db, err := tdb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pcURL := "https://pc.example/index.json"
	pcKey, err := repository.RepositoryIdentityKey(pcURL)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO repositories (id, index_url, repository_key) VALUES (1, ?, ?)`, pcURL, pcKey)
	mustExec(t, db, `INSERT INTO extensions (id, repository_id, package_name, name, version, content_type, lang, apk_url, jar_path, installed)
		VALUES (1, 1, 'eu.kanade.alpha', 'Alpha', '1', 'manga', 'en', 'a.apk', 'C:\Users\rin\jars\alpha.jar', TRUE),
		       (2, 1, 'eu.kanade.beta', 'Beta', '1', 'manga', 'en', 'b.apk', 'C:\Users\rin\jars\beta.jar', TRUE)`)
	mustExec(t, db, `INSERT INTO media (id, extension_id, extension_name, external_id, content_type, title, cover_local_path, added_at)
		VALUES (10, 1, 'Alpha', '/m/1', 'manga', 'Only On PC Source', 'C:\covers\10.jpg', CURRENT_TIMESTAMP),
		       (11, 2, 'Beta', '/m/2', 'manga', 'Shared Source', 'C:\covers\11.jpg', CURRENT_TIMESTAMP)`)
	mustExec(t, db, `INSERT INTO media_sources (id, media_id, kind, extension_id, package_name, external_id) SELECT m.id, m.id, CASE WHEN m.extension_id IS NULL AND m.external_id LIKE 'local%' THEN 'local' ELSE 'extension' END, m.extension_id, COALESCE((SELECT e.package_name FROM extensions e WHERE e.id = m.extension_id), ''), m.external_id FROM media m WHERE NOT EXISTS (SELECT 1 FROM media_sources s WHERE s.media_id = m.id); INSERT INTO chapters (id, media_id, source_id, external_id, number) VALUES (100, 11, 11, '/c/1', 1)`)
	if err := dbtest.AttachMissingSources(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO manga_pages (chapter_id, page_number, local_path) VALUES (100, 1, 'C:\dl\p1.jpg')`)
	mustExec(t, db, `INSERT INTO downloads (chapter_id, status) VALUES (100, 'done')`)
	mustExec(t, db, `INSERT INTO app_settings (key, value) VALUES ('downloads_dir', 'C:\Users\rin\Downloads'), ('auth_password_hash', 'pc-hash')`)
	if e, err := mokusync.Open(context.Background(), db); err != nil || e.Node() == "" {
		t.Fatalf("pc sync identity: %v", err)
	}
	mustExec(t, db, `INSERT OR REPLACE INTO sync_meta (key, value) VALUES ('name', 'Rin PC')`)
	return path
}

// phoneDatabase builds the device being restored onto, with its own extension IDs, settings and identity.
func phoneDatabase(t *testing.T, path string) (node string) {
	t.Helper()
	db, err := tdb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	phoneURL := "https://phone.example/index.json"
	phoneKey, err := repository.RepositoryIdentityKey(phoneURL)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO repositories (id, index_url, repository_key) VALUES (5, ?, ?)`, phoneURL, phoneKey)
	mustExec(t, db, `INSERT INTO extensions (id, repository_id, package_name, name, version, content_type, lang, apk_url, installed)
		VALUES (7, 5, 'eu.kanade.beta', 'Beta', '2', 'manga', 'en', 'b.apk', TRUE)`)
	mustExec(t, db, `INSERT INTO media (id, extension_id, external_id, content_type, title, added_at) VALUES (1, 7, '/old', 'manga', 'Old Phone Title', CURRENT_TIMESTAMP)`)
	if err := dbtest.AttachMissingSources(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO app_settings (key, value) VALUES ('downloads_dir', '/storage/emulated/0/Moku'), ('server_name', 'Phone')`)
	e, err := mokusync.Open(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT OR REPLACE INTO sync_meta (key, value) VALUES ('name', 'Rin Phone')`)
	return e.Node()
}

func TestRestoreSnapshotOntoAnotherDevice(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	pc, err := tdb.Open(pcDatabase(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	snap, err := CreateSnapshot(ctx, pc, filepath.Join(dir, "pc-backups"))
	pcNode := scalar[string](t, pc, `SELECT value FROM sync_meta WHERE key = 'node'`)
	pc.Close()
	if err != nil {
		t.Fatal(err)
	}

	phonePath := filepath.Join(dir, "phone", "tsunagu.db")
	phoneNode := phoneDatabase(t, phonePath)
	backups := filepath.Join(dir, "phone", "backups")

	f, _ := os.Open(snap.Path)
	if err := Stage(ctx, phonePath, f); err != nil {
		t.Fatal(err)
	}
	f.Close()
	restored, err := ApplyPending(ctx, phonePath, backups)
	if err != nil || !restored {
		t.Fatalf("apply: %v, %v", restored, err)
	}

	db, err := tdb.Open(phonePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// The PC's library came over; the phone's old one is gone (it's in the pre-restore copy).
	if n := scalar[int](t, db, `SELECT count(*) FROM media WHERE title = 'Old Phone Title'`); n != 0 {
		t.Error("old phone library still there")
	}
	// Titles follow the phone's own extension IDs; one whose extension the phone lacks has none.
	if id := scalar[sql.NullInt64](t, db, `SELECT extension_id FROM media WHERE title = 'Shared Source'`); !id.Valid || id.Int64 != 7 {
		t.Errorf("shared title extension_id = %v, want the phone's 7", id)
	}
	// One whose extension the phone lacks keeps it, listed but not installed, so it stays in sync and can be
	// installed; nothing from the PC's install (its jar) comes along.
	if v := scalar[string](t, db, `SELECT e.package_name || ':' || e.installed || ':' || coalesce(e.jar_path, '')
		FROM media m JOIN extensions e ON e.id = m.extension_id WHERE m.title = 'Only On PC Source'`); v != "eu.kanade.alpha:0:" {
		t.Errorf("missing extension = %q, want it listed, uninstalled, without a jar", v)
	}
	// The phone kept its settings, extensions and repositories; nothing from Windows leaked in.
	if v := scalar[string](t, db, `SELECT value FROM app_settings WHERE key = 'downloads_dir'`); v != "/storage/emulated/0/Moku" {
		t.Errorf("downloads_dir = %q", v)
	}
	if n := scalar[int](t, db, `SELECT count(*) FROM app_settings WHERE key = 'auth_password_hash'`); n != 0 {
		t.Error("the PC's password came over")
	}
	if n := scalar[int](t, db, `SELECT count(*) FROM extensions WHERE jar_path LIKE 'C:%'`); n != 0 {
		t.Error("the PC's extensions came over")
	}
	if n := scalar[int](t, db, `SELECT count(*) FROM repositories`); n != 2 {
		t.Errorf("repositories = %d, want the phone's plus the one the missing extension comes from", n)
	}
	if n := scalar[int](t, db, `SELECT count(*) FROM repositories WHERE repository_key IS NULL`); n != 0 {
		t.Errorf("restored repositories without stable identity = %d, want 0", n)
	}
	if v := scalar[int](t, db, `SELECT installed FROM extensions WHERE package_name = 'eu.kanade.beta'`); v != 1 {
		t.Error("the phone's own installed extension changed")
	}
	// Files that stayed on the PC are forgotten.
	if n := scalar[int](t, db, `SELECT count(*) FROM downloads`); n != 0 {
		t.Error("downloads came over")
	}
	if n := scalar[int](t, db, `SELECT count(*) FROM media WHERE cover_local_path IS NOT NULL`); n != 0 {
		t.Error("local cover paths came over")
	}
	if n := scalar[int](t, db, `SELECT count(*) FROM manga_pages WHERE local_path IS NOT NULL`); n != 0 {
		t.Error("local page paths came over")
	}
	// A fresh sync identity that owns the restored library, under the phone's name.
	if n := scalar[int](t, db, `SELECT count(*) FROM sync_meta WHERE key <> 'name'`); n != 0 {
		t.Error("sync state came over")
	}
	e, err := mokusync.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if e.Node() == pcNode || e.Node() == phoneNode || e.Node() == "" {
		t.Errorf("sync node %q (pc %q, phone %q): want a fresh one", e.Node(), pcNode, phoneNode)
	}
	if e.Name() != "Rin Phone" {
		t.Errorf("device name %q", e.Name())
	}
	if n := scalar[int](t, db, `SELECT count(*) FROM sync_dirty WHERE kind = 'library'`); n != 2 {
		t.Errorf("restored library queued for sync: %d titles, want 2", n)
	}

	// The database it replaced is kept.
	matches, _ := filepath.Glob(filepath.Join(backups, "pre-restore-*.db"))
	if len(matches) != 1 {
		t.Fatalf("pre-restore copies: %v", matches)
	}
	old, _ := tdb.Open(matches[0])
	defer old.Close()
	if n := scalar[int](t, old, `SELECT count(*) FROM media WHERE title = 'Old Phone Title'`); n != 1 {
		t.Error("pre-restore copy lacks the old library")
	}
	if _, err := os.Stat(PendingPath(phonePath)); !os.IsNotExist(err) {
		t.Error("staged restore left behind")
	}
}

func TestStageRejectsWhatIsntATsunaguDatabase(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "tsunagu.db")

	// The phone app's own library database: SQLite, but not Tsunagu's.
	phoneApp := filepath.Join(dir, "moku_local_library.db")
	other, _ := tdb.OpenRaw(phoneApp)
	mustExec(t, other, `CREATE TABLE library_media (id INTEGER PRIMARY KEY)`)
	mustExec(t, other, `CREATE TABLE folders (id INTEGER PRIMARY KEY)`)
	other.Close()

	newer := filepath.Join(dir, "newer.db")
	n, _ := tdb.Open(newer)
	mustExec(t, n, `INSERT INTO schema_migrations (name) VALUES ('9999_from_the_future.sql')`)
	n.Close()

	cases := map[string]struct {
		src  string
		want error
	}{
		"phone app database": {phoneApp, ErrNotTsunagu},
		"newer tsunagu":      {newer, ErrNewer},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f, _ := os.Open(c.src)
			defer f.Close()
			if err := Stage(ctx, dbPath, f); !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
			if _, err := os.Stat(PendingPath(dbPath)); !os.IsNotExist(err) {
				t.Fatal("rejected file was staged")
			}
		})
	}
	t.Run("not sqlite", func(t *testing.T) {
		if err := Stage(ctx, dbPath, strings.NewReader("PK\x03\x04 a zip")); err == nil {
			t.Fatal("staged a zip")
		}
	})
}

func TestFailedRestoreKeepsTheDatabase(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "tsunagu.db")
	phoneDatabase(t, dbPath)
	// A staged file that rots before the restart.
	_ = os.WriteFile(PendingPath(dbPath), []byte("not a database"), 0o644)

	if restored, err := ApplyPending(ctx, dbPath, filepath.Join(dir, "backups")); err == nil || restored {
		t.Fatalf("got %v, %v; want a failure", restored, err)
	}
	db, _ := tdb.Open(dbPath)
	defer db.Close()
	if n := scalar[int](t, db, `SELECT count(*) FROM media WHERE title = 'Old Phone Title'`); n != 1 {
		t.Error("database changed after a failed restore")
	}
	if _, err := os.Stat(PendingPath(dbPath) + ".failed"); err != nil {
		t.Error("failed snapshot not set aside; it would be retried on every start")
	}
}

func TestRestoreReusesCanonicalRepositoryIdentityInsteadOfURLLiteral(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	backupPath := filepath.Join(dir, "canonical-backup.db")
	backupDB, err := tdb.Open(backupPath)
	if err != nil {
		t.Fatal(err)
	}
	backupURL := "https://backup.example/index.json"
	backupKey, err := repository.RepositoryIdentityKey(backupURL)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, backupDB, `INSERT INTO repositories (id, index_url, name, repository_key)
		VALUES (1, ?, 'Backup repository', ?)`, backupURL, backupKey)
	mustExec(t, backupDB, `INSERT INTO extensions
		(id, repository_id, package_name, name, version, content_type, lang, apk_url, installed)
		VALUES (10, 1, 'eu.example.shared', 'Shared reader', '1', 'manga', 'en', 'backup.apk', TRUE)`)
	mustExec(t, backupDB, `INSERT INTO media
		(id, extension_id, extension_name, external_id, content_type, title, added_at)
		VALUES (100, 10, 'Shared reader', '/title/100', 'manga', 'Restored canonical title', CURRENT_TIMESTAMP)`)
	snapshot, err := CreateSnapshot(ctx, backupDB, filepath.Join(dir, "snapshots"))
	if err != nil {
		t.Fatal(err)
	}
	if err := backupDB.Close(); err != nil {
		t.Fatal(err)
	}

	targetPath := filepath.Join(dir, "target", "tsunagu.db")
	targetDB, err := tdb.Open(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	targetURL := "https://phone-user:phone-secret@BACKUP.example:443/index.json#current"
	targetKey, err := repository.RepositoryIdentityKey(targetURL)
	if err != nil {
		t.Fatal(err)
	}
	if targetKey != backupKey {
		t.Fatalf("test URLs should share canonical identity: %q != %q", targetKey, backupKey)
	}
	mustExec(t, targetDB, `INSERT INTO repositories (id, index_url, name, repository_key)
		VALUES (5, ?, 'Phone repository', ?)`, targetURL, targetKey)
	mustExec(t, targetDB, `INSERT INTO extensions
		(id, repository_id, package_name, name, version, content_type, lang, apk_url, installed, installed_version)
		VALUES (7, 5, 'eu.example.shared', 'Phone reader', '2', 'manga', 'en', 'phone.apk', TRUE, '2')`)
	if err := targetDB.Close(); err != nil {
		t.Fatal(err)
	}

	file, err := os.Open(snapshot.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Stage(ctx, targetPath, file); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if restored, err := ApplyPending(ctx, targetPath, filepath.Join(dir, "backups")); err != nil || !restored {
		t.Fatalf("apply canonical restore: restored=%v err=%v", restored, err)
	}

	restoredDB, err := tdb.Open(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	defer restoredDB.Close()

	if count := scalar[int](t, restoredDB, "SELECT COUNT(*) FROM repositories WHERE repository_key = ?", backupKey); count != 1 {
		t.Fatalf("canonical repository rows after restore = %d, want exactly 1", count)
	}
	if count := scalar[int](t, restoredDB, "SELECT COUNT(*) FROM repositories"); count != 1 {
		t.Fatalf("restore created a duplicate repository row: got %d, want 1", count)
	}
	if got := scalar[string](t, restoredDB, "SELECT index_url FROM repositories WHERE repository_key = ?", backupKey); got != targetURL {
		t.Fatalf("restore overwrote the target's current credentials: %q", got)
	}
	var extID, repoID int64
	var installed bool
	if err := restoredDB.QueryRowContext(ctx, `SELECT e.id, e.repository_id, e.installed
		FROM extensions e WHERE e.package_name = 'eu.example.shared'`).Scan(&extID, &repoID, &installed); err != nil {
		t.Fatal(err)
	}
	if extID != 7 || repoID != 5 || !installed {
		t.Fatalf("restore replaced local extension identity/state: extension=%d repo=%d installed=%v", extID, repoID, installed)
	}
	if id := scalar[sql.NullInt64](t, restoredDB, "SELECT extension_id FROM media WHERE id = 100"); !id.Valid || id.Int64 != 7 {
		t.Fatalf("restored media extension_id = %+v, want target-local extension 7", id)
	}
	if violations := scalar[int](t, restoredDB, "SELECT COUNT(*) FROM pragma_foreign_key_check"); violations != 0 {
		t.Fatalf("restore left %d foreign-key violations", violations)
	}
}

func scopedRestoreDatabase(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := tdb.OpenRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	for _, statement := range []string{
		`PRAGMA foreign_keys = ON`,
		`CREATE TABLE repositories (
			id INTEGER PRIMARY KEY,
			index_url TEXT NOT NULL UNIQUE,
			name TEXT,
			content_type TEXT NOT NULL DEFAULT 'manga',
			added_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			last_synced_at TIMESTAMP,
			repository_key TEXT NOT NULL UNIQUE,
			archived_at TIMESTAMP
		)`,
		`CREATE TABLE extensions (
			id INTEGER PRIMARY KEY,
			runtime_id TEXT NOT NULL UNIQUE,
			repository_id INTEGER NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
			package_name TEXT NOT NULL,
			name TEXT NOT NULL,
			version TEXT NOT NULL,
			content_type TEXT NOT NULL,
			lang TEXT NOT NULL,
			icon_url TEXT,
			icon_local_path TEXT,
			apk_url TEXT NOT NULL,
			jar_url TEXT,
			jar_path TEXT,
			installed BOOLEAN NOT NULL DEFAULT FALSE,
			enabled BOOLEAN NOT NULL DEFAULT TRUE,
			discovered_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			installed_at TIMESTAMP,
			installed_version TEXT,
			is_nsfw BOOLEAN NOT NULL DEFAULT FALSE,
			supports_latest BOOLEAN NOT NULL DEFAULT TRUE,
			source_id INTEGER NOT NULL DEFAULT 0,
			base_url TEXT NOT NULL DEFAULT '',
			UNIQUE(repository_id, package_name)
		)`,
		`CREATE TABLE extension_source_variants (
			repository_key TEXT,
			package_name TEXT NOT NULL,
			source_id INTEGER NOT NULL,
			extension_id INTEGER REFERENCES extensions(id) ON DELETE SET NULL,
			name TEXT NOT NULL DEFAULT '',
			lang TEXT NOT NULL DEFAULT 'all',
			icon_url TEXT,
			content_type TEXT NOT NULL DEFAULT 'manga',
			supports_latest BOOLEAN NOT NULL DEFAULT TRUE,
			base_url TEXT NOT NULL DEFAULT '',
			is_preferred BOOLEAN NOT NULL DEFAULT FALSE,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			available BOOLEAN NOT NULL DEFAULT TRUE,
			PRIMARY KEY(repository_key, package_name, source_id)
		)`,
		`CREATE TRIGGER extension_source_default_insert_v2
		AFTER INSERT ON extensions
		WHEN NEW.source_id != 0 AND NEW.package_name != ''
		BEGIN
			INSERT INTO extension_source_variants
				(repository_key, package_name, source_id, extension_id, name, lang, icon_url,
				 content_type, supports_latest, base_url, is_preferred, available)
			SELECT r.repository_key, NEW.package_name, NEW.source_id, NEW.id, NEW.name, NEW.lang,
				NEW.icon_url, NEW.content_type, NEW.supports_latest, NEW.base_url, TRUE, TRUE
			FROM repositories r
			WHERE r.id = NEW.repository_id AND r.repository_key IS NOT NULL
			ON CONFLICT(repository_key, package_name, source_id) DO UPDATE SET
				extension_id = excluded.extension_id,
				name = excluded.name,
				lang = excluded.lang,
				icon_url = excluded.icon_url,
				content_type = excluded.content_type,
				supports_latest = excluded.supports_latest,
				base_url = excluded.base_url,
				is_preferred = TRUE,
				available = TRUE,
				updated_at = CURRENT_TIMESTAMP;
		END;`,
		`CREATE TABLE media (
			id INTEGER PRIMARY KEY,
			extension_id INTEGER REFERENCES extensions(id) ON DELETE SET NULL,
			external_id TEXT NOT NULL,
			content_type TEXT NOT NULL,
			title TEXT NOT NULL,
			cover_local_path TEXT
		)`,
		`CREATE TABLE app_settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		`CREATE TABLE downloads (id INTEGER PRIMARY KEY, chapter_id INTEGER, status TEXT)`,
		`CREATE TABLE scheduled_deletions (id INTEGER PRIMARY KEY)`,
		`CREATE TABLE manga_pages (chapter_id INTEGER, page_number INTEGER, local_path TEXT)`,
		`CREATE TABLE novel_chapter_content (chapter_id INTEGER PRIMARY KEY, local_path TEXT)`,
		`CREATE TABLE anime_episode_streams (chapter_id INTEGER PRIMARY KEY, local_path TEXT)`,
		`CREATE TABLE sync_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		`CREATE TABLE sync_dirty (id INTEGER PRIMARY KEY, kind TEXT)`,
	} {
		mustExec(t, db, statement)
	}
	return db
}

func insertScopedRestoreRepository(t *testing.T, db *sql.DB, id int64, url, name string) string {
	t.Helper()
	key, err := repository.RepositoryIdentityKey(url)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO repositories (id, index_url, name, repository_key) VALUES (?, ?, ?, ?)`, id, url, name, key)
	return key
}

func TestRestoreCompositeIdentityPreservesDeviceExtensionsAndRegeneratesImportedRuntimeIDs(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	backupPath := filepath.Join(dir, "backup.db")
	phonePath := filepath.Join(dir, "phone.db")
	backupDB := scopedRestoreDatabase(t, backupPath)
	defer backupDB.Close()
	phoneDB := scopedRestoreDatabase(t, phonePath)

	keyA := insertScopedRestoreRepository(t, backupDB, 1, "https://repo-a.example/index.json", "Repository A")
	keyB := insertScopedRestoreRepository(t, backupDB, 2, "https://repo-b.example/index.json", "Repository B")
	phoneKey := insertScopedRestoreRepository(t, phoneDB, 5, "https://phone.example/index.json", "Phone Repository")

	const (
		backupRuntimeA = "10000000-0000-4000-8000-000000000010"
		backupRuntimeB = "10000000-0000-4000-8000-000000000011"
		phoneRuntime   = "20000000-0000-4000-8000-000000000007"
	)
	// The backup contains the same APK package from two different repository owners.
	mustExec(t, backupDB, `INSERT INTO extensions
		(id, runtime_id, repository_id, package_name, name, version, content_type, lang, apk_url, jar_path, installed, source_id)
		VALUES
		(10, ?, 1, 'org.example.shared', 'Shared A', '1', 'manga', 'en', 'a.apk', 'C:\\PC\\a.jar', TRUE, 777),
		(11, ?, 2, 'org.example.shared', 'Shared B', '1', 'manga', 'en', 'b.apk', 'C:\\PC\\b.jar', TRUE, 777)`, backupRuntimeA, backupRuntimeB)
	mustExec(t, backupDB, `INSERT INTO extension_source_variants
		(repository_key, package_name, source_id, extension_id, name, lang, content_type, supports_latest, base_url)
		VALUES
		(?, 'org.example.shared', 888, 10, 'Shared A Portuguese', 'pt-BR', 'manga', TRUE, 'https://repo-a.example/pt'),
		(?, 'org.example.shared', 888, 11, 'Shared B English', 'en', 'manga', FALSE, 'https://repo-b.example/en')`, keyA, keyB)
	mustExec(t, backupDB, `INSERT INTO media (id, extension_id, external_id, content_type, title, cover_local_path)
		VALUES (100, 10, '/a', 'manga', 'Title from A', 'C:\\PC\\a.jpg'),
		       (101, 11, '/b', 'manga', 'Title from B', 'C:\\PC\\b.jpg')`)
	mustExec(t, backupDB, `INSERT INTO app_settings (key, value) VALUES
		('downloads_dir', 'C:\\PC\\Downloads'), ('auth_password_hash', 'backup-secret')`)
	mustExec(t, backupDB, `INSERT INTO sync_meta (key, value) VALUES ('name', 'PC')`)
	mustExec(t, backupDB, `INSERT INTO downloads (id, chapter_id, status) VALUES (1, 1, 'done')`)

	// The receiving device already has that same package from an unrelated repository.
	mustExec(t, phoneDB, `INSERT INTO extensions
		(id, runtime_id, repository_id, package_name, name, version, content_type, lang, apk_url, jar_path, installed, source_id)
		VALUES (7, ?, 5, 'org.example.shared', 'Phone Shared', '2', 'manga', 'en', 'phone.apk', '/phone/shared.jar', TRUE, 777)`, phoneRuntime)
	mustExec(t, phoneDB, `INSERT INTO media (id, extension_id, external_id, content_type, title)
		VALUES (1, 7, '/old', 'manga', 'Old phone title')`)
	mustExec(t, phoneDB, `INSERT INTO app_settings (key, value) VALUES
		('downloads_dir', '/phone/Downloads'), ('auth_password_hash', 'phone-secret')`)
	mustExec(t, phoneDB, `INSERT INTO sync_meta (key, value) VALUES ('name', 'Phone')`)
	if err := phoneDB.Close(); err != nil {
		t.Fatal(err)
	}

	if err := adopt(ctx, backupDB, phonePath, true); err != nil {
		t.Fatalf("adopt composite-identity backup: %v", err)
	}

	// Default variants are relinked to the exact local extension row. Non-default
	// snapshot variants retain their repository provenance until that extension is
	// installed and its runtime publishes the variant again.
	for _, test := range []struct {
		key  string
		name string
	}{
		{key: keyA, name: "Shared A"},
		{key: keyB, name: "Shared B"},
		{key: phoneKey, name: "Phone Shared"},
	} {
		var extensionID, variantExtensionID int64
		if err := backupDB.QueryRowContext(ctx, `
			SELECT e.id FROM extensions e
			JOIN repositories r ON r.id = e.repository_id
			WHERE r.repository_key = ? AND e.package_name = 'org.example.shared'
		`, test.key).Scan(&extensionID); err != nil {
			t.Fatalf("%s extension row: %v", test.name, err)
		}
		if err := backupDB.QueryRowContext(ctx, `
			SELECT extension_id FROM extension_source_variants
			WHERE repository_key = ? AND package_name = 'org.example.shared' AND source_id = 777
		`, test.key).Scan(&variantExtensionID); err != nil {
			t.Fatalf("%s default variant: %v", test.name, err)
		}
		if variantExtensionID != extensionID {
			t.Errorf("%s default variant owner = %d, want local extension %d", test.name, variantExtensionID, extensionID)
		}
	}
	for _, test := range []struct {
		key  string
		lang string
		url  string
	}{
		{key: keyA, lang: "pt-BR", url: "https://repo-a.example/pt"},
		{key: keyB, lang: "en", url: "https://repo-b.example/en"},
	} {
		var gotKey, lang, baseURL string
		var extensionID sql.NullInt64
		if err := backupDB.QueryRowContext(ctx, `
			SELECT repository_key, extension_id, lang, base_url
			FROM extension_source_variants
			WHERE repository_key = ? AND package_name = 'org.example.shared' AND source_id = 888
		`, test.key).Scan(&gotKey, &extensionID, &lang, &baseURL); err != nil {
			t.Fatalf("supplemental variant for %s: %v", test.key, err)
		}
		if gotKey != test.key || extensionID.Valid || lang != test.lang || baseURL != test.url {
			t.Errorf("supplemental variant was mis-scoped or prematurely linked: key=%q extension=%+v lang=%q base=%q", gotKey, extensionID, lang, baseURL)
		}
	}
	if count := scalar[int](t, backupDB, `SELECT COUNT(*) FROM extension_source_variants`); count != 5 {
		t.Errorf("restored source variant count = %d, want 3 default owners + 2 retained variants", count)
	}
	// The PC's two extensions are imported independently and each title resolves to its own repository.
	for _, test := range []struct {
		title string
		key   string
		oldID string
	}{
		{title: "Title from A", key: keyA, oldID: backupRuntimeA},
		{title: "Title from B", key: keyB, oldID: backupRuntimeB},
	} {
		var gotKey, runtimeID string
		var installed bool
		var jarPath sql.NullString
		if err := backupDB.QueryRowContext(ctx, `
			SELECT r.repository_key, e.runtime_id, e.installed, e.jar_path
			FROM media m
			JOIN extensions e ON e.id = m.extension_id
			JOIN repositories r ON r.id = e.repository_id
			WHERE m.title = ?`, test.title).Scan(&gotKey, &runtimeID, &installed, &jarPath); err != nil {
			t.Fatalf("%s extension mapping: %v", test.title, err)
		}
		if gotKey != test.key {
			t.Errorf("%s mapped to repository %q, want %q", test.title, gotKey, test.key)
		}
		if runtimeID == test.oldID || len(runtimeID) != 36 {
			t.Errorf("%s kept foreign/invalid runtime ID %q", test.title, runtimeID)
		}
		if installed || jarPath.Valid {
			t.Errorf("%s imported foreign install state: installed=%v jar=%+v", test.title, installed, jarPath)
		}
	}
	if count := scalar[int](t, backupDB, `SELECT count(*) FROM extensions`); count != 3 {
		t.Errorf("restored extension count = %d, want phone's row plus two repository-scoped imports", count)
	}
	var localRuntime string
	var localInstalled bool
	var localJar string
	if err := backupDB.QueryRowContext(ctx, `
		SELECT runtime_id, installed, jar_path
		FROM extensions e JOIN repositories r ON r.id = e.repository_id
		WHERE r.repository_key = ? AND e.package_name = 'org.example.shared'`, phoneKey).
		Scan(&localRuntime, &localInstalled, &localJar); err != nil {
		t.Fatal(err)
	}
	if localRuntime != phoneRuntime || !localInstalled || localJar != "/phone/shared.jar" {
		t.Errorf("device-local extension was not preserved: runtime=%q installed=%v jar=%q", localRuntime, localInstalled, localJar)
	}
	if count := scalar[int](t, backupDB, `SELECT count(*) FROM repositories`); count != 3 {
		t.Errorf("repository count = %d, want three independent owners", count)
	}
	if got := scalar[string](t, backupDB, `SELECT value FROM app_settings WHERE key = 'downloads_dir'`); got != "/phone/Downloads" {
		t.Errorf("downloads directory = %q, want phone's path", got)
	}
	if got := scalar[string](t, backupDB, `SELECT value FROM app_settings WHERE key = 'auth_password_hash'`); got != "phone-secret" {
		t.Errorf("password setting = %q, want phone's local credential", got)
	}
	if count := scalar[int](t, backupDB, `SELECT count(*) FROM downloads`); count != 0 {
		t.Errorf("download rows imported: %d", count)
	}
	if count := scalar[int](t, backupDB, `SELECT count(*) FROM media WHERE cover_local_path IS NOT NULL`); count != 0 {
		t.Errorf("local cover paths imported: %d", count)
	}
	if count := scalar[int](t, backupDB, `SELECT count(*) FROM pragma_foreign_key_check`); count != 0 {
		t.Errorf("restore left %d foreign-key violations", count)
	}
}

func TestRestoreFreshDeviceRegeneratesEveryRuntimeID(t *testing.T) {
	ctx := context.Background()
	db := scopedRestoreDatabase(t, filepath.Join(t.TempDir(), "fresh.db"))
	defer db.Close()
	insertScopedRestoreRepository(t, db, 1, "https://fresh.example/index.json", "Fresh repository")
	mustExec(t, db, `INSERT INTO extensions
		(id, runtime_id, repository_id, package_name, name, version, content_type, lang, apk_url, jar_path, installed)
		VALUES
		(10, '30000000-0000-4000-8000-000000000010', 1, 'org.example.alpha', 'Alpha', '1', 'manga', 'en', 'a.apk', '/pc/a.jar', TRUE),
		(11, '30000000-0000-4000-8000-000000000011', 1, 'org.example.beta', 'Beta', '1', 'manga', 'en', 'b.apk', '/pc/b.jar', TRUE)`)
	mustExec(t, db, `INSERT INTO media (id, extension_id, external_id, content_type, title)
		VALUES (100, 10, '/a', 'manga', 'Alpha'), (101, 11, '/b', 'manga', 'Beta')`)

	if err := adopt(ctx, db, filepath.Join(t.TempDir(), "no-current-db.db"), false); err != nil {
		t.Fatalf("adopt onto empty device: %v", err)
	}
	rows, err := db.QueryContext(ctx, `SELECT runtime_id, installed, jar_path FROM extensions ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var runtimeID string
		var installed bool
		var jarPath sql.NullString
		if err := rows.Scan(&runtimeID, &installed, &jarPath); err != nil {
			t.Fatal(err)
		}
		if len(runtimeID) != 36 || strings.HasPrefix(runtimeID, "30000000-") {
			t.Errorf("fresh-device restore reused invalid/foreign runtime ID %q", runtimeID)
		}
		if seen[runtimeID] {
			t.Errorf("fresh-device restore generated duplicate runtime ID %q", runtimeID)
		}
		seen[runtimeID] = true
		if installed || jarPath.Valid {
			t.Errorf("fresh-device extension retained foreign install state: installed=%v jar=%+v", installed, jarPath)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 {
		t.Errorf("runtime IDs generated = %d, want 2", len(seen))
	}
}
