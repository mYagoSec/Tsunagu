-- Reinstalling a package can upsert a previously known language variant.
-- The first-install trigger (0034) does not run for ON CONFLICT DO UPDATE,
-- so reconnect source rows when the existing catalog record gets a new extension ID.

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
      AND package_name = NEW.package_name;
END;
