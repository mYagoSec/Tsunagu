-- Persist repository provenance independently of the current extension row.
-- A NULL key is intentional when the source's former owner cannot be demonstrated.
ALTER TABLE extension_source_variants ADD COLUMN repository_key TEXT;
ALTER TABLE media_sources ADD COLUMN repository_key TEXT;
ALTER TABLE media_sources ADD COLUMN repository_name TEXT;

-- Backfill only through the retained extension FK and exact package owner.
-- A remote extension moved to Sideloaded keeps an APK URL and is not reclassified
-- as a locally-originated extension.
UPDATE extension_source_variants
SET repository_key = (
    SELECT r.repository_key
    FROM extensions e
    JOIN repositories r ON r.id = e.repository_id
    WHERE e.id = extension_source_variants.extension_id
      AND e.package_name = extension_source_variants.package_name
      AND (r.index_url != 'local:sideload' OR e.apk_url = '')
)
WHERE extension_id IS NOT NULL
  AND EXISTS (
      SELECT 1
      FROM extensions e
      JOIN repositories r ON r.id = e.repository_id
      WHERE e.id = extension_source_variants.extension_id
        AND e.package_name = extension_source_variants.package_name
        AND r.repository_key IS NOT NULL
        AND (r.index_url != 'local:sideload' OR e.apk_url = '')
  );

UPDATE media_sources
SET repository_key = (
        SELECT r.repository_key
        FROM extensions e
        JOIN repositories r ON r.id = e.repository_id
        WHERE e.id = media_sources.extension_id
          AND e.package_name = media_sources.package_name
          AND (r.index_url != 'local:sideload' OR e.apk_url = '')
    ),
    repository_name = (
        SELECT COALESCE(NULLIF(r.name, ''), r.index_url)
        FROM extensions e
        JOIN repositories r ON r.id = e.repository_id
        WHERE e.id = media_sources.extension_id
          AND e.package_name = media_sources.package_name
          AND (r.index_url != 'local:sideload' OR e.apk_url = '')
    )
WHERE kind = 'extension'
  AND extension_id IS NOT NULL
  AND package_name != ''
  AND EXISTS (
      SELECT 1
      FROM extensions e
      JOIN repositories r ON r.id = e.repository_id
      WHERE e.id = media_sources.extension_id
        AND e.package_name = media_sources.package_name
        AND r.repository_key IS NOT NULL
        AND (r.index_url != 'local:sideload' OR e.apk_url = '')
  );

CREATE INDEX idx_extension_source_variants_repository_identity
    ON extension_source_variants(repository_key, package_name, source_id);
CREATE INDEX idx_media_sources_repository_identity
    ON media_sources(repository_key, package_name, legacy_source_id)
    WHERE repository_key IS NOT NULL;

-- Any new or relinked extension source records a snapshot when the owner is exact.
-- COALESCE preserves a previously-known origin if an extension row is later moved.
CREATE TRIGGER media_source_repository_provenance_insert
AFTER INSERT ON media_sources
WHEN NEW.kind = 'extension'
 AND NEW.extension_id IS NOT NULL
 AND NEW.package_name != ''
 AND NEW.repository_key IS NULL
BEGIN
    UPDATE media_sources
    SET repository_key = COALESCE(repository_key, (
            SELECT r.repository_key
            FROM extensions e
            JOIN repositories r ON r.id = e.repository_id
            WHERE e.id = NEW.extension_id
              AND e.package_name = NEW.package_name
              AND r.repository_key IS NOT NULL
AND (r.index_url != 'local:sideload' OR e.apk_url = '')
        )),
        repository_name = COALESCE(repository_name, (
            SELECT COALESCE(NULLIF(r.name, ''), r.index_url)
            FROM extensions e
            JOIN repositories r ON r.id = e.repository_id
            WHERE e.id = NEW.extension_id
              AND e.package_name = NEW.package_name
              AND r.repository_key IS NOT NULL
AND (r.index_url != 'local:sideload' OR e.apk_url = '')
        ))
    WHERE id = NEW.id
      AND EXISTS (
          SELECT 1
          FROM extensions e
          JOIN repositories r ON r.id = e.repository_id
          WHERE e.id = NEW.extension_id
            AND e.package_name = NEW.package_name
            AND r.repository_key IS NOT NULL
AND (r.index_url != 'local:sideload' OR e.apk_url = '')
      );
END;

CREATE TRIGGER media_source_repository_provenance_update
AFTER UPDATE OF extension_id, package_name ON media_sources
WHEN NEW.kind = 'extension'
 AND NEW.extension_id IS NOT NULL
 AND NEW.package_name != ''
 AND NEW.repository_key IS NULL
BEGIN
    UPDATE media_sources
    SET repository_key = COALESCE(repository_key, (
            SELECT r.repository_key
            FROM extensions e
            JOIN repositories r ON r.id = e.repository_id
            WHERE e.id = NEW.extension_id
              AND e.package_name = NEW.package_name
              AND r.repository_key IS NOT NULL
AND (r.index_url != 'local:sideload' OR e.apk_url = '')
        )),
        repository_name = COALESCE(repository_name, (
            SELECT COALESCE(NULLIF(r.name, ''), r.index_url)
            FROM extensions e
            JOIN repositories r ON r.id = e.repository_id
            WHERE e.id = NEW.extension_id
              AND e.package_name = NEW.package_name
              AND r.repository_key IS NOT NULL
AND (r.index_url != 'local:sideload' OR e.apk_url = '')
        ))
    WHERE id = NEW.id
      AND EXISTS (
          SELECT 1
          FROM extensions e
          JOIN repositories r ON r.id = e.repository_id
          WHERE e.id = NEW.extension_id
            AND e.package_name = NEW.package_name
            AND r.repository_key IS NOT NULL
AND (r.index_url != 'local:sideload' OR e.apk_url = '')
      );
END;

DROP TRIGGER IF EXISTS extension_source_variant_relink;
CREATE TRIGGER extension_source_variant_relink
AFTER INSERT ON extension_source_variants
WHEN NEW.extension_id IS NOT NULL AND NEW.package_name != ''
 AND EXISTS (
     SELECT 1
     FROM extensions owner
     JOIN repositories r ON r.id = owner.repository_id
     WHERE owner.id = NEW.extension_id
       AND owner.package_name = NEW.package_name
       AND r.repository_key IS NEW.repository_key
       AND (r.index_url != 'local:sideload' OR owner.apk_url = '')
 )
BEGIN
    UPDATE media_sources
    SET extension_id = NEW.extension_id,
        extension_name = NEW.name,
        package_name = NEW.package_name,
        repository_key = COALESCE(repository_key, NEW.repository_key),
        repository_name = COALESCE(repository_name, (
            SELECT COALESCE(NULLIF(r.name, ''), r.index_url)
            FROM extensions e
            JOIN repositories r ON r.id = e.repository_id
            WHERE e.id = NEW.extension_id
              AND e.package_name = NEW.package_name
              AND r.repository_key IS NEW.repository_key
              AND (r.index_url != 'local:sideload' OR e.apk_url = '')
        )),
        extension_removed_at = NULL
    WHERE kind = 'extension'
      AND legacy_source_id = NEW.source_id
      AND package_name = NEW.package_name
      AND (extension_id IS NULL OR extension_id = NEW.extension_id)
      AND (
          repository_key = NEW.repository_key
          OR (
              repository_key IS NULL
              AND (
                  extension_id = NEW.extension_id
                  OR (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = NEW.package_name) = 1
              )
          )
      );
END;

DROP TRIGGER IF EXISTS extension_source_variant_relink_update;
CREATE TRIGGER extension_source_variant_relink_update
AFTER UPDATE OF extension_id, available ON extension_source_variants
WHEN NEW.extension_id IS NOT NULL
 AND NEW.available = TRUE
 AND NEW.package_name != ''
 AND EXISTS (
     SELECT 1
     FROM extensions owner
     JOIN repositories r ON r.id = owner.repository_id
     WHERE owner.id = NEW.extension_id
       AND owner.package_name = NEW.package_name
       AND r.repository_key IS NEW.repository_key
       AND (r.index_url != 'local:sideload' OR owner.apk_url = '')
 )
BEGIN
    UPDATE media_sources
    SET extension_id = NEW.extension_id,
        extension_name = NEW.name,
        package_name = NEW.package_name,
        repository_key = COALESCE(repository_key, NEW.repository_key),
        repository_name = COALESCE(repository_name, (
            SELECT COALESCE(NULLIF(r.name, ''), r.index_url)
            FROM extensions e
            JOIN repositories r ON r.id = e.repository_id
            WHERE e.id = NEW.extension_id
              AND e.package_name = NEW.package_name
              AND r.repository_key IS NEW.repository_key
              AND (r.index_url != 'local:sideload' OR e.apk_url = '')
        )),
        extension_removed_at = NULL
    WHERE kind = 'extension'
      AND legacy_source_id = NEW.source_id
      AND package_name = NEW.package_name
      AND (extension_id IS NULL OR extension_id = NEW.extension_id)
      AND (
          repository_key = NEW.repository_key
          OR (
              repository_key IS NULL
              AND (
                  extension_id = NEW.extension_id
                  OR (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = NEW.package_name) = 1
              )
          )
      );
END;

DROP TRIGGER IF EXISTS extension_source_variant_removed;
CREATE TRIGGER extension_source_variant_removed
AFTER DELETE ON extension_source_variants
BEGIN
    UPDATE media_sources
    SET extension_id = NULL,
        extension_removed_at = CURRENT_TIMESTAMP
    WHERE kind = 'extension'
      AND package_name = OLD.package_name
      AND legacy_source_id = OLD.source_id
      AND extension_id = OLD.extension_id
      AND (repository_key IS NULL OR repository_key = OLD.repository_key);
END;

DROP TRIGGER IF EXISTS extension_source_default_insert;
CREATE TRIGGER extension_source_default_insert
AFTER INSERT ON extensions
WHEN NEW.source_id != 0 AND NEW.package_name != ''
BEGIN
    INSERT INTO extension_source_variants
        (package_name, source_id, extension_id, repository_key, name, lang, icon_url, content_type, supports_latest, base_url, is_preferred)
    VALUES
        (NEW.package_name, NEW.source_id, NEW.id,
         (SELECT r.repository_key
          FROM repositories r
          WHERE r.id = NEW.repository_id
            AND (r.index_url != 'local:sideload' OR NEW.apk_url = '')),
         NEW.name, NEW.lang, NEW.icon_url, NEW.content_type, NEW.supports_latest, NEW.base_url, TRUE)
    ON CONFLICT(package_name, source_id) DO UPDATE SET
        extension_id = excluded.extension_id,
        repository_key = COALESCE(extension_source_variants.repository_key, excluded.repository_key),
        is_preferred = TRUE,
        updated_at = CURRENT_TIMESTAMP
    WHERE extension_source_variants.repository_key IS NULL
       OR extension_source_variants.repository_key = excluded.repository_key;
END;

DROP TRIGGER IF EXISTS extension_source_default_update;
CREATE TRIGGER extension_source_default_update
AFTER UPDATE OF source_id ON extensions
WHEN NEW.source_id != 0
 AND NEW.source_id IS NOT OLD.source_id
 AND NEW.package_name != ''
BEGIN
    UPDATE extension_source_variants
    SET is_preferred = FALSE
    WHERE package_name = NEW.package_name
      AND repository_key IS (
          SELECT r.repository_key
          FROM repositories r
          WHERE r.id = NEW.repository_id
            AND (r.index_url != 'local:sideload' OR NEW.apk_url = '')
      );

    INSERT INTO extension_source_variants
        (package_name, source_id, extension_id, repository_key, name, lang, icon_url, content_type, supports_latest, base_url, is_preferred)
    VALUES
        (NEW.package_name, NEW.source_id, NEW.id,
         (SELECT r.repository_key
          FROM repositories r
          WHERE r.id = NEW.repository_id
            AND (r.index_url != 'local:sideload' OR NEW.apk_url = '')),
         NEW.name, NEW.lang, NEW.icon_url, NEW.content_type, NEW.supports_latest, NEW.base_url, TRUE)
    ON CONFLICT(package_name, source_id) DO UPDATE SET
        extension_id = excluded.extension_id,
        repository_key = COALESCE(extension_source_variants.repository_key, excluded.repository_key),
        is_preferred = TRUE,
        updated_at = CURRENT_TIMESTAMP
    WHERE extension_source_variants.repository_key IS NULL
       OR extension_source_variants.repository_key = excluded.repository_key;
END;

DROP TRIGGER IF EXISTS mihon_source_relink_insert;
CREATE TRIGGER mihon_source_relink_insert
AFTER INSERT ON extensions
WHEN NEW.source_id != 0 AND NEW.package_name != ''
BEGIN
    UPDATE media_sources
    SET extension_id = NEW.id,
        extension_name = NEW.name,
        package_name = NEW.package_name,
        repository_key = COALESCE(repository_key, (
            SELECT r.repository_key
            FROM repositories r
            WHERE r.id = NEW.repository_id
              AND (r.index_url != 'local:sideload' OR NEW.apk_url = '')
        )),
        repository_name = COALESCE(repository_name, (
            SELECT COALESCE(NULLIF(r.name, ''), r.index_url)
            FROM repositories r
            WHERE r.id = NEW.repository_id
              AND (r.index_url != 'local:sideload' OR NEW.apk_url = '')
        )),
        extension_removed_at = NULL
    WHERE kind = 'extension'
      AND package_name = NEW.package_name
      AND extension_id IS NULL
      AND legacy_source_id = NEW.source_id
      AND EXISTS (
          SELECT 1
          FROM repositories owner_repo
          WHERE owner_repo.id = NEW.repository_id
            AND (owner_repo.index_url != 'local:sideload' OR NEW.apk_url = '')
      )
      AND (
          repository_key IS NULL
          OR repository_key = (
              SELECT r.repository_key
              FROM repositories r
              WHERE r.id = NEW.repository_id
          )
      )
      AND (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = NEW.package_name) = 1
      AND NOT EXISTS (
          SELECT 1
          FROM media_sources existing
          WHERE existing.id != media_sources.id
            AND existing.kind = 'extension'
            AND existing.package_name = NEW.package_name
            AND existing.external_id = media_sources.external_id
            AND COALESCE(existing.legacy_source_id, 0) = COALESCE(media_sources.legacy_source_id, 0)
      );
END;

DROP TRIGGER IF EXISTS mihon_source_relink_source_id;
CREATE TRIGGER mihon_source_relink_source_id
AFTER UPDATE OF source_id ON extensions
WHEN NEW.source_id != 0
 AND NEW.source_id IS NOT OLD.source_id
 AND NEW.package_name != ''
BEGIN
    UPDATE media_sources
    SET extension_id = NEW.id,
        extension_name = NEW.name,
        package_name = NEW.package_name,
        repository_key = COALESCE(repository_key, (
            SELECT r.repository_key
            FROM repositories r
            WHERE r.id = NEW.repository_id
              AND (r.index_url != 'local:sideload' OR NEW.apk_url = '')
        )),
        repository_name = COALESCE(repository_name, (
            SELECT COALESCE(NULLIF(r.name, ''), r.index_url)
            FROM repositories r
            WHERE r.id = NEW.repository_id
              AND (r.index_url != 'local:sideload' OR NEW.apk_url = '')
        )),
        extension_removed_at = NULL
    WHERE kind = 'extension'
      AND package_name = NEW.package_name
      AND extension_id IS NULL
      AND legacy_source_id = NEW.source_id
      AND EXISTS (
          SELECT 1
          FROM repositories owner_repo
          WHERE owner_repo.id = NEW.repository_id
            AND (owner_repo.index_url != 'local:sideload' OR NEW.apk_url = '')
      )
      AND (
          repository_key IS NULL
          OR repository_key = (
              SELECT r.repository_key
              FROM repositories r
              WHERE r.id = NEW.repository_id
          )
      )
      AND (SELECT COUNT(*) FROM extensions candidate WHERE candidate.package_name = NEW.package_name) = 1
      AND NOT EXISTS (
          SELECT 1
          FROM media_sources existing
          WHERE existing.id != media_sources.id
            AND existing.kind = 'extension'
            AND existing.package_name = NEW.package_name
            AND existing.external_id = media_sources.external_id
            AND COALESCE(existing.legacy_source_id, 0) = COALESCE(media_sources.legacy_source_id, 0)
      );
END;
