CREATE INDEX IF NOT EXISTS idx_sessions_user_id ON sessions(user_id);
CREATE INDEX IF NOT EXISTS idx_media_created ON media_items(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_media_camera_created ON media_items(camera_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_alert_events_created ON alert_events(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_alert_events_camera ON alert_events(camera_id);

CREATE TABLE IF NOT EXISTS alert_rules (
    rule_key        TEXT PRIMARY KEY,
    enabled         INTEGER NOT NULL DEFAULT 1,
    threshold_value REAL,
    cooldown_sec    INTEGER NOT NULL DEFAULT 300,
    updated_at      TEXT NOT NULL
);

INSERT OR IGNORE INTO alert_rules(rule_key, enabled, threshold_value, cooldown_sec, updated_at) VALUES
    ('print_started',  1, NULL, 300,   strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    ('print_finished', 1, NULL, 120,   strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    ('print_failed',   1, NULL, 120,   strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    ('pi_overheat',    1, 72.0, 900,   strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    ('pi_throttled',   1, NULL, 1800,  strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    ('camera_online',  1, NULL, 120,   strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    ('camera_offline', 1, NULL, 600,   strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    ('quota_warn',     1, 90.0, 21600, strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now'));
