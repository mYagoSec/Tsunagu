-- A package can register several source IDs, one for each content language.
-- Keep the imported Mihon source ID permanently so chapter requests can be routed
-- to the exact language implementation within the installed APK/JAR.

DROP TRIGGER IF EXISTS mihon_source_relink_insert;
DROP TRIGGER IF EXISTS mihon_source_relink_source_id;
DROP INDEX IF EXISTS idx_media_sources_identity;

-- Two language variants may share the same package and external URL. Their original
-- source IDs are part of the identity and must not collide.
CREATE UNIQUE INDEX idx_media_sources_identity
    ON media_sources(package_name, external_id, COALESCE(legacy_source_id, 0))
    WHERE kind = 'extension' AND package_name != '';

CREATE TRIGGER mihon_source_relink_insert
AFTER INSERT ON extensions
WHEN NEW.source_id != 0
BEGIN
    UPDATE media_sources
    SET extension_id = NEW.id,
        extension_name = NEW.name,
        package_name = NEW.package_name,
        extension_removed_at = NULL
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
            AND COALESCE(existing.legacy_source_id, 0) = COALESCE(media_sources.legacy_source_id, 0)
      );
END;

CREATE TRIGGER mihon_source_relink_source_id
AFTER UPDATE OF source_id ON extensions
WHEN NEW.source_id != 0 AND OLD.source_id IS NOT NEW.source_id
BEGIN
    UPDATE media_sources
    SET extension_id = NEW.id,
        extension_name = NEW.name,
        package_name = NEW.package_name,
        extension_removed_at = NULL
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
            AND COALESCE(existing.legacy_source_id, 0) = COALESCE(media_sources.legacy_source_id, 0)
      );
END;
