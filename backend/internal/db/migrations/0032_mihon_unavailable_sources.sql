-- Preserve the numeric source identity from Mihon backups when the extension is not
-- present in this database. The source remains a normal library entry with its
-- metadata and chapters, but cannot serve pages until a matching extension returns.

ALTER TABLE media_sources ADD COLUMN legacy_source_id INTEGER;

CREATE INDEX idx_media_sources_legacy_source
    ON media_sources(legacy_source_id)
    WHERE legacy_source_id IS NOT NULL;

-- A source can be imported before its extension has ever been installed. Once an
-- extension is added and its Mihon source ID is known, reconnect those preserved
-- source records. If the same package/entry already exists, leave the legacy
-- record untouched rather than violating identity uniqueness or merging silently.
CREATE TRIGGER mihon_source_relink_insert
AFTER INSERT ON extensions
WHEN NEW.source_id != 0
BEGIN
    UPDATE media_sources
    SET extension_id = NEW.id,
        extension_name = NEW.name,
        package_name = NEW.package_name,
        extension_removed_at = NULL,
        legacy_source_id = NULL
    WHERE kind = 'extension'
      AND extension_id IS NULL
      AND legacy_source_id = NEW.source_id
      AND NOT EXISTS (
          SELECT 1
          FROM media_sources existing
          WHERE existing.id != media_sources.id
            AND existing.kind = 'extension'
            AND existing.package_name = NEW.package_name
            AND existing.external_id = media_sources.external_id
      );
END;

-- Extension source IDs are sometimes populated after the repository row is
-- first inserted. Handle that path as well as the insert path above.
CREATE TRIGGER mihon_source_relink_source_id
AFTER UPDATE OF source_id ON extensions
WHEN NEW.source_id != 0 AND OLD.source_id IS NOT NEW.source_id
BEGIN
    UPDATE media_sources
    SET extension_id = NEW.id,
        extension_name = NEW.name,
        package_name = NEW.package_name,
        extension_removed_at = NULL,
        legacy_source_id = NULL
    WHERE kind = 'extension'
      AND extension_id IS NULL
      AND legacy_source_id = NEW.source_id
      AND NOT EXISTS (
          SELECT 1
          FROM media_sources existing
          WHERE existing.id != media_sources.id
            AND existing.kind = 'extension'
            AND existing.package_name = NEW.package_name
            AND existing.external_id = media_sources.external_id
      );
END;
