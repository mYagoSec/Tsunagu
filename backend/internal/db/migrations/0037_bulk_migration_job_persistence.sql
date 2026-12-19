-- Persist the latest bulk source migration so interrupted work can be
-- recovered and explicitly resumed after the Tsunagu process restarts.
CREATE TABLE migration_job_state (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    payload TEXT NOT NULL,
    interrupted BOOLEAN NOT NULL DEFAULT FALSE,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
