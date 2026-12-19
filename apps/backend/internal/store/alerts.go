package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

// AlertChannel stores a Telegram, Discord, or generic webhook notification target.
type AlertChannel struct {
	ID         string    `json:"id"`
	Kind       string    `json:"kind"` // telegram | discord | webhook
	Name       string    `json:"name"`
	ConfigJSON string    `json:"config_json"`
	Enabled    bool      `json:"enabled"`
	CreatedAt  time.Time `json:"created_at"`
}

// AlertEvent records a dispatched alert for audit history and cooldown deduplication.
type AlertEvent struct {
	ID        string    `json:"id"`
	CameraID  string    `json:"camera_id,omitempty"`
	RuleKey   string    `json:"rule_key"`
	DedupeKey string    `json:"dedupe_key"`
	Message   string    `json:"message"`
	CreatedAt time.Time `json:"created_at"`
}

// CreateAlertChannel inserts a notification channel.
func (s *Store) CreateAlertChannel(ctx context.Context, ch AlertChannel) (AlertChannel, error) {
	if ch.ID == "" {
		ch.ID = uuid.NewString()
	}
	if ch.CreatedAt.IsZero() {
		ch.CreatedAt = time.Now().UTC()
	}
	en := 0
	if ch.Enabled {
		en = 1
	}
	_, err := s.writer.ExecContext(ctx, `
		INSERT INTO alert_channels(id, kind, name, config_json, enabled, created_at)
		VALUES(?, ?, ?, ?, ?, ?)
	`, ch.ID, ch.Kind, ch.Name, ch.ConfigJSON, en, formatTime(ch.CreatedAt))
	if err != nil {
		return AlertChannel{}, err
	}
	return ch, nil
}

// ListAlertChannels returns all alert channels.
func (s *Store) ListAlertChannels(ctx context.Context) ([]AlertChannel, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, kind, name, config_json, enabled, created_at
		FROM alert_channels ORDER BY created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]AlertChannel, 0)
	for rows.Next() {
		ch, err := scanAlertChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ch)
	}
	return out, rows.Err()
}

// GetAlertChannel fetches a single alert channel by ID.
func (s *Store) GetAlertChannel(ctx context.Context, id string) (AlertChannel, error) {
	row := s.reader.QueryRowContext(ctx, `
		SELECT id, kind, name, config_json, enabled, created_at
		FROM alert_channels WHERE id = ?
	`, id)
	return scanAlertChannel(row)
}

// UpdateAlertChannel updates an existing alert channel.
func (s *Store) UpdateAlertChannel(ctx context.Context, ch AlertChannel) error {
	en := 0
	if ch.Enabled {
		en = 1
	}
	res, err := s.writer.ExecContext(ctx, `
		UPDATE alert_channels SET name = ?, config_json = ?, enabled = ? WHERE id = ?
	`, ch.Name, ch.ConfigJSON, en, ch.ID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteAlertChannel removes an alert channel.
func (s *Store) DeleteAlertChannel(ctx context.Context, id string) error {
	res, err := s.writer.ExecContext(ctx, `DELETE FROM alert_channels WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// RecordAlertEvent persists a sent alert event.
func (s *Store) RecordAlertEvent(ctx context.Context, ev AlertEvent) (AlertEvent, error) {
	if ev.ID == "" {
		ev.ID = uuid.NewString()
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	var camID any
	if ev.CameraID != "" {
		camID = ev.CameraID
	}
	_, err := s.writer.ExecContext(ctx, `
		INSERT INTO alert_events(id, camera_id, rule_key, dedupe_key, message, created_at)
		VALUES(?, ?, ?, ?, ?, ?)
	`, ev.ID, camID, ev.RuleKey, ev.DedupeKey, ev.Message, formatTime(ev.CreatedAt))
	if err != nil {
		return AlertEvent{}, err
	}
	return ev, nil
}

// LastAlertEventTime returns the timestamp of the most recent alert with dedupeKey (zero if none).
func (s *Store) LastAlertEventTime(ctx context.Context, dedupeKey string) (time.Time, error) {
	var created string
	err := s.reader.QueryRowContext(ctx, `
		SELECT created_at FROM alert_events WHERE dedupe_key = ? ORDER BY created_at DESC LIMIT 1
	`, dedupeKey).Scan(&created)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return parseTime(created), nil
}

// ListAlertEvents returns recent alert events newest-first.
func (s *Store) ListAlertEvents(ctx context.Context, limit int) ([]AlertEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, camera_id, rule_key, dedupe_key, message, created_at
		FROM alert_events ORDER BY created_at DESC LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]AlertEvent, 0)
	for rows.Next() {
		var ev AlertEvent
		var camID sql.NullString
		var created string
		if err := rows.Scan(&ev.ID, &camID, &ev.RuleKey, &ev.DedupeKey, &ev.Message, &created); err != nil {
			return nil, err
		}
		ev.CameraID = camID.String
		ev.CreatedAt = parseTime(created)
		out = append(out, ev)
	}
	return out, rows.Err()
}

func scanAlertChannel(r rowScanner) (AlertChannel, error) {
	var ch AlertChannel
	var en int
	var created string
	err := r.Scan(&ch.ID, &ch.Kind, &ch.Name, &ch.ConfigJSON, &en, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return AlertChannel{}, ErrNotFound
	}
	if err != nil {
		return AlertChannel{}, err
	}
	ch.Enabled = en != 0
	ch.CreatedAt = parseTime(created)
	return ch, nil
}
