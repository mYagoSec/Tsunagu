-- Compact only removal tombstones without scanning the full CRDT operation log.
-- The primary key already orders (origin, seq), but it cannot efficiently filter
-- type='remove' when ordinary set operations greatly outnumber tombstones.
CREATE INDEX idx_sync_ops_remove_origin_seq
    ON sync_ops(origin, seq)
    WHERE type = 'remove';
