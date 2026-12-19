CREATE TABLE IF NOT EXISTS users (
    id            TEXT PRIMARY KEY,
    username      TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    created_at    TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS sessions (
    token_hash TEXT PRIMARY KEY,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions(expires_at);

CREATE TABLE IF NOT EXISTS cameras (
    id                    TEXT PRIMARY KEY,
    slug                  TEXT NOT NULL UNIQUE,
    name                  TEXT NOT NULL,
    token_hash            TEXT NOT NULL UNIQUE,
    mode                  TEXT NOT NULL DEFAULT 'on_demand',
    profile_json          TEXT NOT NULL,
    controls_json         TEXT NOT NULL,
    timelapse_config_json TEXT NOT NULL,
    last_seen_at          TEXT,
    created_at            TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS media_items (
    id           TEXT PRIMARY KEY,
    camera_id    TEXT NOT NULL REFERENCES cameras(id) ON DELETE CASCADE,
    kind         TEXT NOT NULL,
    title        TEXT NOT NULL,
    object_key   TEXT NOT NULL UNIQUE,
    thumb_key    TEXT NOT NULL DEFAULT '',
    content_type TEXT NOT NULL,
    size_bytes   INTEGER NOT NULL,
    duration_sec INTEGER NOT NULL DEFAULT 0,
    pinned       INTEGER NOT NULL DEFAULT 0,
    meta_json    TEXT NOT NULL DEFAULT '{}',
    created_at   TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_media_items_created ON media_items(pinned, created_at);
CREATE INDEX IF NOT EXISTS idx_media_items_camera  ON media_items(camera_id, kind, created_at DESC);

CREATE TABLE IF NOT EXISTS alert_channels (
    id          TEXT PRIMARY KEY,
    kind        TEXT NOT NULL,
    name        TEXT NOT NULL,
    config_json TEXT NOT NULL,
    enabled     INTEGER NOT NULL DEFAULT 1,
    created_at  TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS alert_events (
    id         TEXT PRIMARY KEY,
    camera_id  TEXT REFERENCES cameras(id) ON DELETE SET NULL,
    rule_key   TEXT NOT NULL,
    dedupe_key TEXT NOT NULL,
    message    TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_alert_events_dedupe ON alert_events(dedupe_key, created_at DESC);
