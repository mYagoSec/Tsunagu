-- Preserve every language-specific Source ID exposed by a multi-language APK/JAR.
-- The catalog is intentionally keyed by package + source ID and survives repository deletion;
-- a later reinstall can reconnect imported media sources even if the extension row was removed.
CREATE TABLE extension_source_variants (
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
    PRIMARY KEY(package_name, source_id)
);
CREATE INDEX idx_extension_source_variants_extension ON extension_source_variants(extension_id);
CREATE INDEX idx_extension_source_variants_source_id ON extension_source_variants(source_id);

-- Backfill the default source recorded by older builds, and migrate existing source rows
-- to a stable source identity before variant-aware reads begin.
INSERT INTO extension_source_variants
    (package_name, source_id, extension_id, name, lang, icon_url, content_type, supports_latest, base_url, is_preferred)
SELECT package_name, source_id, id, name, lang, icon_url, content_type, supports_latest, base_url, TRUE
FROM extensions
WHERE source_id != 0
ON CONFLICT(package_name, source_id) DO UPDATE SET
    extension_id = excluded.extension_id,
    name = excluded.name,
    lang = excluded.lang,
    icon_url = excluded.icon_url,
    content_type = excluded.content_type,
    supports_latest = excluded.supports_latest,
    base_url = excluded.base_url,
    is_preferred = TRUE,
    updated_at = CURRENT_TIMESTAMP;

UPDATE media_sources
SET legacy_source_id = (
    SELECT e.source_id FROM extensions e WHERE e.id = media_sources.extension_id
)
WHERE kind = 'extension'
  AND legacy_source_id IS NULL
  AND extension_id IS NOT NULL
  AND EXISTS (SELECT 1 FROM extensions e WHERE e.id = media_sources.extension_id AND e.source_id != 0);

-- When an extension is installed after a backup import, reconnect all matching source rows.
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
      AND package_name = NEW.package_name;
END;

-- If a variant disappears in a later version, don't silently point its imported titles at
-- a different language source. Preserve the catalog metadata and mark those rows unavailable.
CREATE TRIGGER extension_source_variant_removed
AFTER DELETE ON extension_source_variants
BEGIN
    UPDATE media_sources
    SET extension_id = NULL,
        extension_removed_at = CURRENT_TIMESTAMP
    WHERE kind = 'extension'
      AND package_name = OLD.package_name
      AND legacy_source_id = OLD.source_id
      AND extension_id = OLD.extension_id;
END;

-- Also register the compatibility/default source on extension-row insert/update.
CREATE TRIGGER extension_source_default_insert
AFTER INSERT ON extensions
WHEN NEW.source_id != 0
BEGIN
    INSERT INTO extension_source_variants
        (package_name, source_id, extension_id, name, lang, icon_url, content_type, supports_latest, base_url, is_preferred)
    VALUES
        (NEW.package_name, NEW.source_id, NEW.id, NEW.name, NEW.lang, NEW.icon_url, NEW.content_type, NEW.supports_latest, NEW.base_url, TRUE)
    ON CONFLICT(package_name, source_id) DO UPDATE SET
        extension_id = excluded.extension_id,
        name = excluded.name,
        lang = excluded.lang,
        icon_url = excluded.icon_url,
        content_type = excluded.content_type,
        supports_latest = excluded.supports_latest,
        base_url = excluded.base_url,
        is_preferred = TRUE,
        updated_at = CURRENT_TIMESTAMP;
END;

CREATE TRIGGER extension_source_default_update
AFTER UPDATE OF source_id ON extensions
WHEN NEW.source_id != 0 AND OLD.source_id IS NOT NEW.source_id
BEGIN
    UPDATE extension_source_variants SET is_preferred = FALSE WHERE package_name = NEW.package_name;
    INSERT INTO extension_source_variants
        (package_name, source_id, extension_id, name, lang, icon_url, content_type, supports_latest, base_url, is_preferred)
    VALUES
        (NEW.package_name, NEW.source_id, NEW.id, NEW.name, NEW.lang, NEW.icon_url, NEW.content_type, NEW.supports_latest, NEW.base_url, TRUE)
    ON CONFLICT(package_name, source_id) DO UPDATE SET
        extension_id = excluded.extension_id,
        name = excluded.name,
        lang = excluded.lang,
        icon_url = excluded.icon_url,
        content_type = excluded.content_type,
        supports_latest = excluded.supports_latest,
        base_url = excluded.base_url,
        is_preferred = TRUE,
        updated_at = CURRENT_TIMESTAMP;
END;
