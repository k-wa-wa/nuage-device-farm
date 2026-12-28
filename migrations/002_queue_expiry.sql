ALTER TABLE wait_queue
    ADD COLUMN IF NOT EXISTS heartbeat_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ADD COLUMN IF NOT EXISTS claim_expires_at TIMESTAMPTZ;

CREATE UNIQUE INDEX IF NOT EXISTS wait_queue_assigned_device_idx
    ON wait_queue (assigned_device_id)
    WHERE status = 'assigned' AND assigned_device_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS wait_queue_heartbeat_idx
    ON wait_queue (status, heartbeat_at)
    WHERE status = 'waiting';

CREATE INDEX IF NOT EXISTS wait_queue_claim_expires_idx
    ON wait_queue (status, claim_expires_at)
    WHERE status = 'assigned';
