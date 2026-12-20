-- Normalize any pre-existing variable-width RFC3339 / RFC3339Nano TEXT timestamps
-- to the canonical 30-character fixed-width UTC layout (YYYY-MM-DDTHH:MM:SS.fffffffffZ)
-- so SQLite lexicographical TEXT ordering and comparisons are strictly monotonic.

UPDATE schema_migrations
SET applied_at = CASE
    WHEN applied_at LIKE '____-__-__T__:__:__Z' AND length(applied_at) = 20
        THEN substr(applied_at, 1, 19) || '.000000000Z'
    WHEN applied_at LIKE '____-__-__T__:__:__.%Z' AND length(applied_at) BETWEEN 22 AND 29
        THEN substr(substr(applied_at, 1, length(applied_at) - 1) || '000000000', 1, 29) || 'Z'
    WHEN strftime('%Y-%m-%dT%H:%M:%f000000Z', applied_at) IS NOT NULL
        THEN strftime('%Y-%m-%dT%H:%M:%f000000Z', applied_at)
    ELSE applied_at
END
WHERE applied_at IS NOT NULL
  AND applied_at != ''
  AND NOT (applied_at LIKE '____-__-__T__:__:__._________Z' AND length(applied_at) = 30);

UPDATE users
SET created_at = CASE
    WHEN created_at LIKE '____-__-__T__:__:__Z' AND length(created_at) = 20
        THEN substr(created_at, 1, 19) || '.000000000Z'
    WHEN created_at LIKE '____-__-__T__:__:__.%Z' AND length(created_at) BETWEEN 22 AND 29
        THEN substr(substr(created_at, 1, length(created_at) - 1) || '000000000', 1, 29) || 'Z'
    WHEN strftime('%Y-%m-%dT%H:%M:%f000000Z', created_at) IS NOT NULL
        THEN strftime('%Y-%m-%dT%H:%M:%f000000Z', created_at)
    ELSE created_at
END
WHERE created_at IS NOT NULL
  AND created_at != ''
  AND NOT (created_at LIKE '____-__-__T__:__:__._________Z' AND length(created_at) = 30);

UPDATE sessions
SET expires_at = CASE
    WHEN expires_at LIKE '____-__-__T__:__:__Z' AND length(expires_at) = 20
        THEN substr(expires_at, 1, 19) || '.000000000Z'
    WHEN expires_at LIKE '____-__-__T__:__:__.%Z' AND length(expires_at) BETWEEN 22 AND 29
        THEN substr(substr(expires_at, 1, length(expires_at) - 1) || '000000000', 1, 29) || 'Z'
    WHEN strftime('%Y-%m-%dT%H:%M:%f000000Z', expires_at) IS NOT NULL
        THEN strftime('%Y-%m-%dT%H:%M:%f000000Z', expires_at)
    ELSE expires_at
END
WHERE expires_at IS NOT NULL
  AND expires_at != ''
  AND NOT (expires_at LIKE '____-__-__T__:__:__._________Z' AND length(expires_at) = 30);

UPDATE sessions
SET created_at = CASE
    WHEN created_at LIKE '____-__-__T__:__:__Z' AND length(created_at) = 20
        THEN substr(created_at, 1, 19) || '.000000000Z'
    WHEN created_at LIKE '____-__-__T__:__:__.%Z' AND length(created_at) BETWEEN 22 AND 29
        THEN substr(substr(created_at, 1, length(created_at) - 1) || '000000000', 1, 29) || 'Z'
    WHEN strftime('%Y-%m-%dT%H:%M:%f000000Z', created_at) IS NOT NULL
        THEN strftime('%Y-%m-%dT%H:%M:%f000000Z', created_at)
    ELSE created_at
END
WHERE created_at IS NOT NULL
  AND created_at != ''
  AND NOT (created_at LIKE '____-__-__T__:__:__._________Z' AND length(created_at) = 30);

UPDATE cameras
SET last_seen_at = CASE
    WHEN last_seen_at LIKE '____-__-__T__:__:__Z' AND length(last_seen_at) = 20
        THEN substr(last_seen_at, 1, 19) || '.000000000Z'
    WHEN last_seen_at LIKE '____-__-__T__:__:__.%Z' AND length(last_seen_at) BETWEEN 22 AND 29
        THEN substr(substr(last_seen_at, 1, length(last_seen_at) - 1) || '000000000', 1, 29) || 'Z'
    WHEN strftime('%Y-%m-%dT%H:%M:%f000000Z', last_seen_at) IS NOT NULL
        THEN strftime('%Y-%m-%dT%H:%M:%f000000Z', last_seen_at)
    ELSE last_seen_at
END
WHERE last_seen_at IS NOT NULL
  AND last_seen_at != ''
  AND NOT (last_seen_at LIKE '____-__-__T__:__:__._________Z' AND length(last_seen_at) = 30);

UPDATE cameras
SET created_at = CASE
    WHEN created_at LIKE '____-__-__T__:__:__Z' AND length(created_at) = 20
        THEN substr(created_at, 1, 19) || '.000000000Z'
    WHEN created_at LIKE '____-__-__T__:__:__.%Z' AND length(created_at) BETWEEN 22 AND 29
        THEN substr(substr(created_at, 1, length(created_at) - 1) || '000000000', 1, 29) || 'Z'
    WHEN strftime('%Y-%m-%dT%H:%M:%f000000Z', created_at) IS NOT NULL
        THEN strftime('%Y-%m-%dT%H:%M:%f000000Z', created_at)
    ELSE created_at
END
WHERE created_at IS NOT NULL
  AND created_at != ''
  AND NOT (created_at LIKE '____-__-__T__:__:__._________Z' AND length(created_at) = 30);

UPDATE media_items
SET created_at = CASE
    WHEN created_at LIKE '____-__-__T__:__:__Z' AND length(created_at) = 20
        THEN substr(created_at, 1, 19) || '.000000000Z'
    WHEN created_at LIKE '____-__-__T__:__:__.%Z' AND length(created_at) BETWEEN 22 AND 29
        THEN substr(substr(created_at, 1, length(created_at) - 1) || '000000000', 1, 29) || 'Z'
    WHEN strftime('%Y-%m-%dT%H:%M:%f000000Z', created_at) IS NOT NULL
        THEN strftime('%Y-%m-%dT%H:%M:%f000000Z', created_at)
    ELSE created_at
END
WHERE created_at IS NOT NULL
  AND created_at != ''
  AND NOT (created_at LIKE '____-__-__T__:__:__._________Z' AND length(created_at) = 30);

UPDATE alert_channels
SET created_at = CASE
    WHEN created_at LIKE '____-__-__T__:__:__Z' AND length(created_at) = 20
        THEN substr(created_at, 1, 19) || '.000000000Z'
    WHEN created_at LIKE '____-__-__T__:__:__.%Z' AND length(created_at) BETWEEN 22 AND 29
        THEN substr(substr(created_at, 1, length(created_at) - 1) || '000000000', 1, 29) || 'Z'
    WHEN strftime('%Y-%m-%dT%H:%M:%f000000Z', created_at) IS NOT NULL
        THEN strftime('%Y-%m-%dT%H:%M:%f000000Z', created_at)
    ELSE created_at
END
WHERE created_at IS NOT NULL
  AND created_at != ''
  AND NOT (created_at LIKE '____-__-__T__:__:__._________Z' AND length(created_at) = 30);

UPDATE alert_events
SET created_at = CASE
    WHEN created_at LIKE '____-__-__T__:__:__Z' AND length(created_at) = 20
        THEN substr(created_at, 1, 19) || '.000000000Z'
    WHEN created_at LIKE '____-__-__T__:__:__.%Z' AND length(created_at) BETWEEN 22 AND 29
        THEN substr(substr(created_at, 1, length(created_at) - 1) || '000000000', 1, 29) || 'Z'
    WHEN strftime('%Y-%m-%dT%H:%M:%f000000Z', created_at) IS NOT NULL
        THEN strftime('%Y-%m-%dT%H:%M:%f000000Z', created_at)
    ELSE created_at
END
WHERE created_at IS NOT NULL
  AND created_at != ''
  AND NOT (created_at LIKE '____-__-__T__:__:__._________Z' AND length(created_at) = 30);

UPDATE alert_rules
SET updated_at = CASE
    WHEN updated_at LIKE '____-__-__T__:__:__Z' AND length(updated_at) = 20
        THEN substr(updated_at, 1, 19) || '.000000000Z'
    WHEN updated_at LIKE '____-__-__T__:__:__.%Z' AND length(updated_at) BETWEEN 22 AND 29
        THEN substr(substr(updated_at, 1, length(updated_at) - 1) || '000000000', 1, 29) || 'Z'
    WHEN strftime('%Y-%m-%dT%H:%M:%f000000Z', updated_at) IS NOT NULL
        THEN strftime('%Y-%m-%dT%H:%M:%f000000Z', updated_at)
    ELSE updated_at
END
WHERE updated_at IS NOT NULL
  AND updated_at != ''
  AND NOT (updated_at LIKE '____-__-__T__:__:__._________Z' AND length(updated_at) = 30);
