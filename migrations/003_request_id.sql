ALTER TABLE leases
    ADD COLUMN IF NOT EXISTS request_id TEXT NOT NULL DEFAULT '';

CREATE UNIQUE INDEX IF NOT EXISTS leases_caller_request_id_idx
    ON leases (caller_spiffe_id, request_id)
    WHERE request_id <> '';

ALTER TABLE wait_queue
    ADD COLUMN IF NOT EXISTS request_id TEXT NOT NULL DEFAULT '';

CREATE UNIQUE INDEX IF NOT EXISTS wait_queue_caller_request_id_idx
    ON wait_queue (caller_spiffe_id, request_id)
    WHERE request_id <> '';
