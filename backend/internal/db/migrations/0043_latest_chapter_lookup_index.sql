-- Supports one indexed newest-chapter lookup per active source instead of
-- evaluating a correlated media-wide lookup for every chapter candidate.
CREATE INDEX idx_chapters_source_number_order
    ON chapters(source_id, number DESC, source_order DESC);
