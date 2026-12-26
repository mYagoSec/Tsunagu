-- The library's batched chapter metrics repeatedly scope chapter rows by both
-- media_id and the active source_id. Existing single/partially ordered indexes
-- still scanned alternate-source chapters for each selected title.
-- BenchmarkLibraryChapterMetrics exercises this lookup with large title batches.
CREATE INDEX idx_chapters_media_source_number
    ON chapters(media_id, source_id, number);
