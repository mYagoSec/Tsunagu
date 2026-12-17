-- Mihon imports whose extension was missing at import time retain only the
-- numeric Source ID. Their package_name is empty until a matching variant is
-- discovered on a later install. Source IDs are the stable identity in this case.

DROP TRIGGER IF EXISTS extension_source_variant_relink;
CREATE TRIGGER extension_source_variant_relink
AFTER INSERT ON extension_source_variants
WHEN NEW.extension_id IS NOT NULL
BEGIN
    UPDATE media_sources
    SET extension_id = NEW.extension_id,
        extension_name = NEW.name,
        package_name = NEW.package_name,
        extension_removed_at = NULL
    WHERE kind = 'extension'
      AND legacy_source_id = NEW.source_id
      AND (package_name = '' OR package_name = NEW.package_name);
END;

DROP TRIGGER IF EXISTS extension_source_variant_relink_update;
CREATE TRIGGER extension_source_variant_relink_update
AFTER UPDATE OF extension_id ON extension_source_variants
WHEN NEW.extension_id IS NOT NULL AND OLD.extension_id IS NOT NEW.extension_id
BEGIN
    UPDATE media_sources
    SET extension_id = NEW.extension_id,
        extension_name = NEW.name,
        package_name = NEW.package_name,
        extension_removed_at = NULL
    WHERE kind = 'extension'
      AND legacy_source_id = NEW.source_id
      AND (package_name = '' OR package_name = NEW.package_name);
END;
