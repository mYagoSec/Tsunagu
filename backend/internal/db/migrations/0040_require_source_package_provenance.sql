-- Imported Mihon source IDs are only meaningful together with their retained
-- package name. Earlier migrations could attach a package-less row by numeric
-- source ID alone, which can silently assign a saved title to the wrong repo.
--
-- Keep both reinstall paths strict: extension-row lifecycle and source-variant
-- lifecycle must require the package provenance to match exactly.

DROP TRIGGER IF EXISTS mihon_source_relink_insert;
DROP TRIGGER IF EXISTS mihon_source_relink_source_id;

CREATE TRIGGER mihon_source_relink_insert
AFTER INSERT ON extensions
WHEN NEW.source_id != 0 AND NEW.package_name != ''
BEGIN
    UPDATE media_sources
    SET extension_id = NEW.id,
        extension_name = NEW.name,
        package_name = NEW.package_name,
        extension_removed_at = NULL
    WHERE kind = 'extension'
      AND package_name = NEW.package_name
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
WHEN NEW.source_id != 0
 AND NEW.source_id IS NOT OLD.source_id
 AND NEW.package_name != ''
BEGIN
    UPDATE media_sources
    SET extension_id = NEW.id,
        extension_name = NEW.name,
        package_name = NEW.package_name,
        extension_removed_at = NULL
    WHERE kind = 'extension'
      AND package_name = NEW.package_name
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

DROP TRIGGER IF EXISTS extension_source_variant_relink;
CREATE TRIGGER extension_source_variant_relink
AFTER INSERT ON extension_source_variants
WHEN NEW.extension_id IS NOT NULL AND NEW.package_name != ''
BEGIN
    UPDATE media_sources
    SET extension_id = NEW.extension_id,
        extension_name = NEW.name,
        package_name = NEW.package_name,
        extension_removed_at = NULL
    WHERE kind = 'extension'
      AND package_name = NEW.package_name
      AND legacy_source_id = NEW.source_id
      AND (extension_id IS NULL OR extension_id = NEW.extension_id);
END;

DROP TRIGGER IF EXISTS extension_source_variant_relink_update;
CREATE TRIGGER extension_source_variant_relink_update
AFTER UPDATE OF extension_id, available ON extension_source_variants
WHEN NEW.extension_id IS NOT NULL
 AND NEW.available = TRUE
 AND NEW.package_name != ''
BEGIN
    UPDATE media_sources
    SET extension_id = NEW.extension_id,
        extension_name = NEW.name,
        package_name = NEW.package_name,
        extension_removed_at = NULL
    WHERE kind = 'extension'
      AND package_name = NEW.package_name
      AND legacy_source_id = NEW.source_id
      AND (extension_id IS NULL OR extension_id = NEW.extension_id);
END;
