package backup

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	tdb "tsunagu/backend/internal/db"
)

var (
	ErrNotTsunagu = errors.New("this isn't a Tsunagu database")
	ErrNewer      = errors.New("this database comes from a newer Tsunagu; update this server first")
)

// PendingPath is where a staged restore waits for the next start.
func PendingPath(dbPath string) string { return dbPath + ".restore" }

// Inspect checks that path is a Tsunagu database this build can open and migrate.
func Inspect(ctx context.Context, path string) error {
	conn, err := tdb.OpenRaw(path)
	if err != nil {
		return err
	}
	defer conn.Close()

	var ok string
	if err := conn.QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&ok); err != nil {
		return fmt.Errorf("%w (%v)", ErrNotTsunagu, err)
	}
	if ok != "ok" {
		return fmt.Errorf("the database is damaged: %s", ok)
	}
	rows, err := conn.QueryContext(ctx, `SELECT name FROM schema_migrations`)
	if err != nil {
		return ErrNotTsunagu
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		if !tdb.KnownMigration(name) {
			return fmt.Errorf("%w (it has %s)", ErrNewer, name)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var media int
	if n == 0 || conn.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'media'`).Scan(&media) != nil || media == 0 {
		return ErrNotTsunagu
	}
	return nil
}

// Stage checks src and sets it to replace the database at dbPath on the next start.
func Stage(ctx context.Context, dbPath string, src io.Reader) error {
	pending := PendingPath(dbPath)
	tmp := pending + ".tmp"
	removeDB(tmp)
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, src)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = Inspect(ctx, tmp)
	}
	if err != nil {
		removeDB(tmp)
		return err
	}
	removeDB(pending)
	return os.Rename(tmp, pending)
}

// StageSnapshot stages one of this server's own snapshots, by name.
func StageSnapshot(ctx context.Context, dbPath, dir, name string) error {
	if filepath.Base(name) != name || filepath.Ext(name) != ".db" {
		return fmt.Errorf("invalid snapshot name %q", name)
	}
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	defer f.Close()
	return Stage(ctx, dbPath, f)
}

func ApplyPending(ctx context.Context, dbPath, dir string) (bool, error) {
	pending := PendingPath(dbPath)
	if _, err := os.Stat(pending); err != nil {
		return false, nil
	}
	fail := func(err error) (bool, error) {
		// Set the snapshot aside so the server still starts on its own database.
		_ = os.Rename(pending, pending+".failed")
		return false, fmt.Errorf("restoring the database: %w", err)
	}
	if err := Inspect(ctx, pending); err != nil {
		return fail(err)
	}

	_, statErr := os.Stat(dbPath)
	current := statErr == nil
	if current {
		// Bring it to this build's schema too, so its rows line up with the restored database's columns.
		cur, err := tdb.Open(dbPath)
		if err != nil {
			return fail(err)
		}
		cur.Close()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fail(err)
		}
		undo := filepath.Join(dir, "pre-restore-"+time.Now().Format("20060102-150405")+".db")
		if err := vacuumInto(ctx, dbPath, undo); err != nil {
			return fail(fmt.Errorf("keeping a copy of the current database: %w", err))
		}
	}

	conn, err := tdb.Open(pending) // brings an older snapshot up to this build's schema
	if err != nil {
		return fail(err)
	}
	err = adopt(ctx, conn, dbPath, current)
	if err == nil {
		_, err = conn.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	if cerr := conn.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fail(err)
	}

	removeDB(dbPath)
	for _, suffix := range []string{"-wal", "-shm"} {
		_ = os.Remove(pending + suffix)
	}
	if err := os.Rename(pending, dbPath); err != nil {
		return false, fmt.Errorf("restoring the database: %w", err)
	}
	return true, nil
}

func adopt(ctx context.Context, conn *sql.DB, dbPath string, current bool) error {
	c, err := conn.Conn(ctx) // ATTACH and TEMP tables belong to one connection
	if err != nil {
		return err
	}
	defer c.Close()
	if current {
		if _, err := c.ExecContext(ctx, `ATTACH DATABASE ? AS cur`, dbPath); err != nil {
			return err
		}
		defer c.ExecContext(context.Background(), `DETACH DATABASE cur`)
	}

	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	repositoryScopedExtensions, hasRuntimeID, schemaErr := extensionRestoreIdentityMode(ctx, tx)
	if schemaErr != nil {
		err = schemaErr
	}
	exec := func(q string, args ...any) {
		if err == nil {
			if _, e := tx.ExecContext(ctx, q, args...); e != nil {
				err = fmt.Errorf("%w (%s)", e, q)
			}
		}
	}

	// Titles point at extensions by row ID, which differ between devices. Preserve the
	// repository identity too, so restore never reattaches a title to another index that
	// happens to publish the same APK package name.
	exec(`CREATE TEMP TABLE restore_media_ext AS
		SELECT m.id AS media_id, e.package_name, r.repository_key
		FROM media m
		JOIN extensions e ON e.id = m.extension_id
		JOIN repositories r ON r.id = e.repository_id`)
	// SELECT * would include generated columns such as extensions.needs_update, which can't be inserted.
	copyTable := func(table string) {
		if err != nil {
			return
		}
		var cols []string
		rows, qerr := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
		if qerr != nil {
			err = qerr
			return
		}
		for rows.Next() {
			var c string
			if serr := rows.Scan(&c); serr != nil {
				err = serr
				break
			}
			cols = append(cols, `"`+c+`"`)
		}
		rows.Close()
		list := strings.Join(cols, ", ")
		exec(`INSERT INTO main."` + table + `" (` + list + `) SELECT ` + list + ` FROM cur."` + table + `"`)
	}
	if current {
		exec(`CREATE TEMP TABLE restore_repos AS SELECT * FROM main.repositories`)
		exec(`CREATE TEMP TABLE restore_exts AS SELECT * FROM main.extensions`)
		exec(`DELETE FROM app_settings`)
		copyTable("app_settings")
		exec(`DELETE FROM extensions`)
		exec(`DELETE FROM repositories`)
		copyTable("repositories")
		copyTable("extensions")
		exec(`INSERT INTO repositories
			(index_url, name, content_type, added_at, last_synced_at, repository_key, archived_at)
			SELECT s.index_url, s.name, s.content_type, s.added_at, s.last_synced_at, s.repository_key, s.archived_at
			FROM restore_repos s
			WHERE NOT EXISTS (SELECT 1 FROM repositories r WHERE r.repository_key = s.repository_key)
			  AND EXISTS (
				SELECT 1 FROM restore_exts e
				JOIN restore_media_ext m ON m.repository_key = s.repository_key AND m.package_name = e.package_name
				WHERE e.repository_id = s.id
			  )`)

		if err == nil {
			if restoreErr := restoreMissingExtensions(ctx, tx, repositoryScopedExtensions, hasRuntimeID); restoreErr != nil {
				err = restoreErr
			}
		}
		exec(`DROP TABLE restore_repos`)
		exec(`DROP TABLE restore_exts`)
	} else {
		// A device with no database yet: keep the catalog, but nothing is installed here.
		exec(`DELETE FROM app_settings`)
		exec(`UPDATE extensions SET installed = FALSE, installed_at = NULL, jar_path = NULL, icon_local_path = NULL`)
		if err == nil && hasRuntimeID {
			if regenerateErr := regenerateExtensionRuntimeIDs(ctx, tx); regenerateErr != nil {
				err = regenerateErr
			}
		}
	}
	// In the composite schema a title may only resolve to the exact repository
	// recorded in the backup. The unique-package fallback exists solely for legacy
	// global-package databases where that was the only representable identity.
	repositoryMatch := "r.repository_key = repo.repository_key"
	if !repositoryScopedExtensions {
		repositoryMatch += " OR (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = e.package_name) = 1"
	}
	exec(fmt.Sprintf(`
		UPDATE media SET extension_id = (
			SELECT e.id
			FROM extensions e
			JOIN repositories repo ON repo.id = e.repository_id
			JOIN restore_media_ext r
			  ON r.package_name = e.package_name
			 AND (%s)
			WHERE r.media_id = media.id
			ORDER BY CASE WHEN r.repository_key = repo.repository_key THEN 0 ELSE 1 END
			LIMIT 1)
		WHERE id IN (SELECT media_id FROM restore_media_ext)
	`, repositoryMatch))
	exec(`DROP TABLE restore_media_ext`)

	// Downloaded and cached files stayed on the other device.
	exec(`DELETE FROM downloads`)
	exec(`DELETE FROM scheduled_deletions`)
	exec(`UPDATE media SET cover_local_path = NULL`)
	exec(`UPDATE manga_pages SET local_path = NULL`)
	exec(`UPDATE novel_chapter_content SET local_path = NULL`)
	exec(`UPDATE anime_episode_streams SET local_path = NULL`)

	// Sync last, since the writes above queue sync changes.
	if err == nil {
		var tables []string
		rows, qerr := tx.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE 'sync\_%' ESCAPE '\'`)
		if qerr != nil {
			return qerr
		}
		for rows.Next() {
			var t string
			if serr := rows.Scan(&t); serr != nil {
				rows.Close()
				return serr
			}
			tables = append(tables, t)
		}
		rows.Close()
		for _, t := range tables {
			exec(`DELETE FROM "` + t + `"`)
		}
	}
	if current {
		exec(`INSERT INTO sync_meta (key, value) SELECT key, value FROM cur.sync_meta WHERE key = 'name'`)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}



// extensionRestoreIdentityMode identifies the schema contract without guessing from
// a version number. Old databases have UNIQUE(package_name); the repository-scoped
// rebuild has UNIQUE(repository_id, package_name). runtime_id is present only after
// that rebuild and must always be generated locally when extensions are imported.
func extensionRestoreIdentityMode(ctx context.Context, tx *sql.Tx) (repositoryScoped, hasRuntimeID bool, err error) {
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM pragma_table_info('extensions') WHERE name = 'runtime_id'
	)`).Scan(&hasRuntimeID); err != nil {
		return false, false, fmt.Errorf("inspect extension runtime identity: %w", err)
	}

	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_index_list('extensions') WHERE "unique" = 1`)
	if err != nil {
		return false, hasRuntimeID, fmt.Errorf("inspect extension identity indexes: %w", err)
	}
	var indexes []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return false, hasRuntimeID, fmt.Errorf("read extension identity index: %w", err)
		}
		indexes = append(indexes, name)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, hasRuntimeID, fmt.Errorf("iterate extension identity indexes: %w", err)
	}
	if err := rows.Close(); err != nil {
		return false, hasRuntimeID, fmt.Errorf("close extension identity indexes: %w", err)
	}

	globalPackageUnique := false
	repositoryPackageUnique := false
	for _, index := range indexes {
		columnRows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_index_info(?) ORDER BY seqno`, index)
		if err != nil {
			return false, hasRuntimeID, fmt.Errorf("inspect extension identity index %q: %w", index, err)
		}
		var columns []string
		for columnRows.Next() {
			var name string
			if err := columnRows.Scan(&name); err != nil {
				columnRows.Close()
				return false, hasRuntimeID, fmt.Errorf("read columns for extension index %q: %w", index, err)
			}
			columns = append(columns, name)
		}
		if err := columnRows.Err(); err != nil {
			columnRows.Close()
			return false, hasRuntimeID, fmt.Errorf("iterate columns for extension index %q: %w", index, err)
		}
		if err := columnRows.Close(); err != nil {
			return false, hasRuntimeID, fmt.Errorf("close columns for extension index %q: %w", index, err)
		}
		switch strings.Join(columns, "\x1f") {
		case "package_name":
			globalPackageUnique = true
		case "repository_id\x1fpackage_name":
			repositoryPackageUnique = true
		}
	}

	if globalPackageUnique {
		return false, hasRuntimeID, nil
	}
	if repositoryPackageUnique {
		return true, hasRuntimeID, nil
	}
	return false, hasRuntimeID, errors.New("unsupported extension identity schema: neither package_name nor repository_id/package_name is uniquely constrained")
}

type restoreExtensionRecord struct {
	repositoryID   int64
	packageName    string
	name           string
	version        string
	contentType    string
	lang           string
	iconURL        sql.NullString
	apkURL         string
	jarURL         sql.NullString
	enabled        bool
	discoveredAt   any
	isNSFW         bool
	supportsLatest bool
	sourceID       int64
	baseURL        string
}

// restoreMissingExtensions keeps old global-package databases compatible while
// using repository + package identity after the composite-key rebuild. Imported
// rows receive fresh runtime IDs; IDs and installed state from the backup are not
// portable to this device.
func restoreMissingExtensions(ctx context.Context, tx *sql.Tx, repositoryScoped, hasRuntimeID bool) error {
	identityMatch := "e.package_name = s.package_name"
	if repositoryScoped {
		identityMatch = "e.repository_id = r.id AND e.package_name = s.package_name"
	}
	query := fmt.Sprintf(`
		SELECT r.id, s.package_name, s.name, s.version, s.content_type, s.lang,
		       s.icon_url, s.apk_url, s.jar_url, s.enabled, s.discovered_at,
		       s.is_nsfw, s.supports_latest, s.source_id, s.base_url
		FROM restore_exts s
		JOIN restore_repos sr ON sr.id = s.repository_id
		JOIN repositories r ON r.repository_key = sr.repository_key
		WHERE EXISTS (
			SELECT 1 FROM restore_media_ext m
			WHERE m.repository_key = sr.repository_key
			  AND m.package_name = s.package_name
		)
		  AND NOT EXISTS (
			SELECT 1 FROM extensions e
			WHERE %s
		)`, identityMatch)

	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("find extensions needed by restored library: %w", err)
	}
	var candidates []restoreExtensionRecord
	for rows.Next() {
		var record restoreExtensionRecord
		if err := rows.Scan(
			&record.repositoryID, &record.packageName, &record.name, &record.version,
			&record.contentType, &record.lang, &record.iconURL, &record.apkURL,
			&record.jarURL, &record.enabled, &record.discoveredAt, &record.isNSFW,
			&record.supportsLatest, &record.sourceID, &record.baseURL,
		); err != nil {
			rows.Close()
			return fmt.Errorf("read extension needed by restored library: %w", err)
		}
		candidates = append(candidates, record)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate extensions needed by restored library: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close extensions needed by restored library: %w", err)
	}

	for _, record := range candidates {
		columns := `repository_id, package_name, name, version, content_type, lang, icon_url, apk_url, jar_url, installed, enabled, discovered_at, is_nsfw, supports_latest, source_id, base_url`
		values := `VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, FALSE, ?, ?, ?, ?, ?, ?)`
		args := []any{
			record.repositoryID, record.packageName, record.name, record.version,
			record.contentType, record.lang, record.iconURL, record.apkURL, record.jarURL,
			record.enabled, record.discoveredAt, record.isNSFW, record.supportsLatest,
			record.sourceID, record.baseURL,
		}
		if hasRuntimeID {
			runtimeID, err := newRestoreRuntimeID()
			if err != nil {
				return fmt.Errorf("generate local runtime ID for extension %q: %w", record.packageName, err)
			}
			columns = "runtime_id, " + columns
			values = `VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, FALSE, ?, ?, ?, ?, ?, ?)`
			args = append([]any{runtimeID}, args...)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO extensions ("+columns+") "+values, args...); err != nil {
			return fmt.Errorf("restore extension %q from repository row %d: %w", record.packageName, record.repositoryID, err)
		}
	}
	return nil
}

// regenerateExtensionRuntimeIDs is used only when restoring onto a device with
// no existing database. Every extension then originates from another device, so
// none of its runtime IDs may be reused locally.
func regenerateExtensionRuntimeIDs(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM extensions ORDER BY id`)
	if err != nil {
		return fmt.Errorf("read extension IDs for fresh restore: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("read extension ID for fresh restore: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate extension IDs for fresh restore: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close extension IDs for fresh restore: %w", err)
	}
	for _, id := range ids {
		runtimeID, err := newRestoreRuntimeID()
		if err != nil {
			return fmt.Errorf("generate local runtime ID for extension row %d: %w", id, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE extensions SET runtime_id = ? WHERE id = ?`, runtimeID, id); err != nil {
			return fmt.Errorf("assign local runtime ID to extension row %d: %w", id, err)
		}
	}
	return nil
}

func newRestoreRuntimeID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16]), nil
}

func vacuumInto(ctx context.Context, src, dest string) error {
	conn, err := tdb.OpenRaw(src)
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.ExecContext(ctx, `VACUUM INTO ?`, dest)
	return err
}

// removeDB removes a SQLite file and the journals next to it.
func removeDB(path string) {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		_ = os.Remove(path + suffix)
	}
}
