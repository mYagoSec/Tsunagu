-- Repository identities are backfilled by migrateRepositoryIdentityFoundation in Go.
-- Keep the hash algorithm and URL canonicalization out of SQL.
ALTER TABLE repositories ADD COLUMN repository_key TEXT;
ALTER TABLE repositories ADD COLUMN archived_at TIMESTAMP;
