-- Keep source variant provenance when an extension no longer publishes a language/source.
-- Availability is independent from ownership: the former can change without losing the latter.
ALTER TABLE extension_source_variants
    ADD COLUMN available BOOLEAN NOT NULL DEFAULT TRUE CHECK (available IN (TRUE, FALSE));

DROP TRIGGER IF EXISTS extension_source_default_insert;
CREATE TRIGGER extension_source_default_insert
AFTER INSERT ON extensions
WHEN NEW.source_id != 0
BEGIN
    INSERT INTO extension_source_variants
        (package_name, source_id, extension_id, name, lang, icon_url, content_type, supports_latest, base_url, is_preferred, available)
    VALUES
        (NEW.package_name, NEW.source_id, NEW.id, NEW.name, NEW.lang, NEW.icon_url, NEW.content_type, NEW.supports_latest, NEW.base_url, TRUE, TRUE)
    ON CONFLICT(package_name, source_id) DO UPDATE SET
        extension_id = excluded.extension_id,
        is_preferred = TRUE,
        available = TRUE,
        updated_at = CURRENT_TIMESTAMP;
END;

DROP TRIGGER IF EXISTS extension_source_default_update;
CREATE TRIGGER extension_source_default_update
AFTER UPDATE OF source_id ON extensions
WHEN NEW.source_id != 0 AND OLD.source_id IS NOT NEW.source_id
BEGIN
    UPDATE extension_source_variants
    SET is_preferred = FALSE, updated_at = CURRENT_TIMESTAMP
    WHERE extension_id = NEW.id;
    INSERT INTO extension_source_variants
        (package_name, source_id, extension_id, name, lang, icon_url, content_type, supports_latest, base_url, is_preferred, available)
    VALUES
        (NEW.package_name, NEW.source_id, NEW.id, NEW.name, NEW.lang, NEW.icon_url, NEW.content_type, NEW.supports_latest, NEW.base_url, TRUE, TRUE)
    ON CONFLICT(package_name, source_id) DO UPDATE SET
        extension_id = excluded.extension_id,
        is_preferred = TRUE,
        available = TRUE,
        updated_at = CURRENT_TIMESTAMP;
END;


-- An upsert of a previously known variant is an UPDATE, not an INSERT. Re-link
-- retained media sources when the repository/extension publishes that variant again.
DROP TRIGGER IF EXISTS extension_source_variant_relink_update;
CREATE TRIGGER extension_source_variant_relink_update
AFTER UPDATE OF extension_id, available ON extension_source_variants
WHEN NEW.extension_id IS NOT NULL AND NEW.available = TRUE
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
