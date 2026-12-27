CREATE TABLE IF NOT EXISTS schema_migrations (
    version INTEGER PRIMARY KEY,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS devices (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    hostname TEXT NOT NULL UNIQUE,
    device_type TEXT NOT NULL,
    tags TEXT[] NOT NULL DEFAULT '{}',
    network TEXT NOT NULL,
    disabled BOOLEAN NOT NULL DEFAULT FALSE,
    needs_attention BOOLEAN NOT NULL DEFAULT FALSE,
    attention_reason TEXT NOT NULL DEFAULT '',
    health_status TEXT NOT NULL DEFAULT 'unknown',
    health_error_kind TEXT NOT NULL DEFAULT '',
    health_message TEXT NOT NULL DEFAULT '',
    last_checked_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS leases (
    id TEXT PRIMARY KEY,
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    app TEXT NOT NULL,
    branch TEXT NOT NULL,
    requested_tags TEXT[] NOT NULL DEFAULT '{}',
    caller_spiffe_id TEXT NOT NULL,
    secret_hash BYTEA NOT NULL,
    status TEXT NOT NULL,
    ended_reason TEXT NOT NULL DEFAULT '',
    started_at TIMESTAMPTZ NOT NULL,
    last_activity_at TIMESTAMPTZ NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    ended_at TIMESTAMPTZ
);

-- 同じ台に同時に 2 つ以上の有効な貸出を作らせない
CREATE UNIQUE INDEX IF NOT EXISTS leases_active_device_idx
    ON leases (device_id)
    WHERE status = 'active';

CREATE INDEX IF NOT EXISTS leases_status_expires_idx
    ON leases (status, expires_at);

CREATE TABLE IF NOT EXISTS reservations (
    id TEXT PRIMARY KEY,
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    reserved_by TEXT NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    mode TEXT NOT NULL,
    starts_at TIMESTAMPTZ NOT NULL,
    ends_at TIMESTAMPTZ,
    released_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS reservations_device_active_idx
    ON reservations (device_id, starts_at)
    WHERE released_at IS NULL;

CREATE TABLE IF NOT EXISTS wait_queue (
    id TEXT PRIMARY KEY,
    app TEXT NOT NULL,
    branch TEXT NOT NULL,
    requested_tags TEXT[] NOT NULL DEFAULT '{}',
    caller_spiffe_id TEXT NOT NULL,
    queue_secret_hash BYTEA NOT NULL,
    status TEXT NOT NULL,
    assigned_device_id TEXT REFERENCES devices(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS wait_queue_waiting_idx
    ON wait_queue (status, created_at);
