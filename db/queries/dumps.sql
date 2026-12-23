-- Agent-side SQL dump download queries. The chunks are
-- ciphertext sealed to a key only the panel holds; nothing here reads or writes a
-- plaintext byte, a key or a credential except the sealed input, which the agent
-- alone opens.

-- name: ClaimDbDump :one
-- queued -> running, and the sealed input (the panel's public key) is handed over
-- exactly once: it is nulled in the same statement that returns it.
UPDATE db_dumps AS r
SET status = 'running', started_at = now(), sealed_input = NULL
FROM db_dumps AS old
WHERE r.id = $1 AND old.id = r.id AND r.status = 'queued'
RETURNING r.id, r.project_id, r.database_id, r.user_id,
          old.sealed_input AS sealed_input, r.key_id;

-- name: GetDbDump :one
SELECT * FROM db_dumps WHERE id = $1;

-- name: InsertDbDumpChunk :exec
INSERT INTO db_dump_chunks (dump_id, seq, sealed_body) VALUES ($1, $2, $3);

-- name: FinishDbDumpReady :execrows
-- The link works once and for 10 minutes. token_hash was stored by the panel.
UPDATE db_dumps
SET status = 'ready', chunk_count = $2, bytes = $3,
    expires_at = now() + make_interval(mins => sqlc.arg(ttl_minutes)::int),
    finished_at = now(), error_code = NULL
WHERE id = $1 AND status = 'running';

-- name: FinishDbDumpFailed :execrows
UPDATE db_dumps
SET status = 'failed', error_code = $2, finished_at = now(), sealed_input = NULL,
    expires_at = NULL, chunk_count = NULL, bytes = NULL
WHERE id = $1 AND status IN ('queued', 'running');

-- name: DeleteDbDumpChunks :execrows
DELETE FROM db_dump_chunks WHERE dump_id = $1;

-- name: SweepDbDumpsExpire :execrows
-- A finished dump nobody downloaded in time (or a download that never ended) is over.
UPDATE db_dumps
SET status = 'expired', finished_at = COALESCE(finished_at, now())
WHERE status IN ('ready', 'downloading') AND expires_at < now();

-- name: SweepDbDumpsStale :execrows
-- A dump that has been running for 30 minutes belongs to a dead agent or a hung helper.
UPDATE db_dumps
SET status = 'failed', error_code = 'interrupted', finished_at = now(), sealed_input = NULL
WHERE status = 'running' AND started_at < now() - interval '30 minutes';

-- name: SweepDbDumpsQueued :execrows
-- A queued dump whose job never ran (and whose key the panel forgot) is not kept.
UPDATE db_dumps
SET status = 'failed', error_code = 'interrupted', finished_at = now(), sealed_input = NULL
WHERE status = 'queued' AND created_at < now() - interval '30 minutes';

-- name: FailRunningDbDumps :execrows
-- At agent start nothing is running: whatever the last process was dumping is lost.
UPDATE db_dumps
SET status = 'failed', error_code = 'interrupted', finished_at = now(), sealed_input = NULL
WHERE status = 'running';

-- name: SweepDbDumpChunks :execrows
-- Chunks of a dump that is over (done, failed or expired). The panel deletes each
-- chunk as it streams it; this is for everything it could not.
DELETE FROM db_dump_chunks c
USING db_dumps d
WHERE d.id = c.dump_id AND d.status IN ('done', 'failed', 'expired');

-- name: SweepDbDumpRows :execrows
-- Metadata (no content) is kept for 30 days.
DELETE FROM db_dumps
WHERE created_at < now() - interval '30 days' AND status IN ('done', 'failed', 'expired');
