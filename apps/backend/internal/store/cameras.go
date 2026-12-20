package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,31}$`)

// Camera represents a registered Pi Zero 2 W camera node.
type Camera struct {
	ID              string                   `json:"id"`
	Slug            string                   `json:"slug"`
	Name            string                   `json:"name"`
	TokenHash       string                   `json:"-"`
	Mode            protocol.StreamMode      `json:"mode"`
	Profile         protocol.StreamProfile   `json:"profile"`
	Controls        protocol.CameraControls  `json:"controls"`
	TimelapseConfig protocol.TimelapseConfig `json:"timelapse_config"`
	LastSeenAt      *time.Time               `json:"last_seen_at,omitempty"`
	CreatedAt       time.Time                `json:"created_at"`
}

// StreamPath returns the canonical MediaMTX path name for this camera.
func (c Camera) StreamPath() string {
	return "cam_" + c.Slug
}

// ValidateSlug checks that a camera slug is safe for MediaMTX paths and OCI object keys.
func ValidateSlug(slug string) error {
	if !slugPattern.MatchString(slug) {
		return fmt.Errorf("slug must match %s", slugPattern.String())
	}
	return nil
}

// NormalizeSlug derives a safe lowercase slug from a human camera name.
func NormalizeSlug(input string) string {
	s := strings.ToLower(strings.TrimSpace(input))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 32 {
		out = strings.Trim(out[:32], "-")
	}
	return out
}

// CreateCamera inserts a new camera with sensible Pi Zero 2 W defaults.
func (s *Store) CreateCamera(ctx context.Context, name, slug, tokenHash string) (Camera, error) {
	if err := ValidateSlug(slug); err != nil {
		return Camera{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return Camera{}, errors.New("camera name must not be empty")
	}
	if strings.TrimSpace(tokenHash) == "" {
		return Camera{}, errors.New("camera tokenHash must not be empty")
	}

	profile, _ := protocol.PresetProfile("1080p15")
	controls := protocol.CameraControls{RotationDeg: 0, AWB: "auto"}
	tlCfg := protocol.DefaultTimelapseConfig()

	cam := Camera{
		ID:              uuid.NewString(),
		Slug:            slug,
		Name:            name,
		TokenHash:       tokenHash,
		Mode:            protocol.StreamModeOnDemand,
		Profile:         profile,
		Controls:        controls,
		TimelapseConfig: tlCfg,
		CreatedAt:       time.Now().UTC(),
	}

	pJSON, err := json.Marshal(cam.Profile)
	if err != nil {
		return Camera{}, fmt.Errorf("marshal camera profile: %w", err)
	}
	cJSON, err := json.Marshal(cam.Controls)
	if err != nil {
		return Camera{}, fmt.Errorf("marshal camera controls: %w", err)
	}
	tJSON, err := json.Marshal(cam.TimelapseConfig)
	if err != nil {
		return Camera{}, fmt.Errorf("marshal camera timelapse_config: %w", err)
	}

	_, err = s.writer.ExecContext(ctx, `
		INSERT INTO cameras(id, slug, name, token_hash, mode, profile_json, controls_json, timelapse_config_json, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, cam.ID, cam.Slug, cam.Name, cam.TokenHash, string(cam.Mode), string(pJSON), string(cJSON), string(tJSON), formatTime(cam.CreatedAt))
	if err != nil {
		return Camera{}, fmt.Errorf("insert camera: %w", err)
	}
	return cam, nil
}

// ListCameras returns all registered cameras ordered by creation time.
func (s *Store) ListCameras(ctx context.Context) ([]Camera, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, slug, name, token_hash, mode, profile_json, controls_json, timelapse_config_json, last_seen_at, created_at
		FROM cameras
		ORDER BY created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]Camera, 0)
	for rows.Next() {
		cam, err := scanCamera(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, cam)
	}
	return out, rows.Err()
}

// GetCamera fetches a camera by ID.
func (s *Store) GetCamera(ctx context.Context, id string) (Camera, error) {
	row := s.reader.QueryRowContext(ctx, `
		SELECT id, slug, name, token_hash, mode, profile_json, controls_json, timelapse_config_json, last_seen_at, created_at
		FROM cameras WHERE id = ?
	`, id)
	return scanCamera(row)
}

// GetCameraBySlug fetches a camera by slug.
func (s *Store) GetCameraBySlug(ctx context.Context, slug string) (Camera, error) {
	row := s.reader.QueryRowContext(ctx, `
		SELECT id, slug, name, token_hash, mode, profile_json, controls_json, timelapse_config_json, last_seen_at, created_at
		FROM cameras WHERE slug = ?
	`, slug)
	return scanCamera(row)
}

// GetCameraByTokenHash authenticates an edge agent bearer token hash.
func (s *Store) GetCameraByTokenHash(ctx context.Context, tokenHash string) (Camera, error) {
	row := s.reader.QueryRowContext(ctx, `
		SELECT id, slug, name, token_hash, mode, profile_json, controls_json, timelapse_config_json, last_seen_at, created_at
		FROM cameras WHERE token_hash = ?
	`, tokenHash)
	return scanCamera(row)
}

// UpdateCamera updates mutable camera metadata, mode, profile, controls, and timelapse config.
func (s *Store) UpdateCamera(ctx context.Context, cam Camera) error {
	cam.Name = strings.TrimSpace(cam.Name)
	if cam.Name == "" {
		return errors.New("camera name must not be empty")
	}
	pJSON, err := json.Marshal(cam.Profile)
	if err != nil {
		return err
	}
	cJSON, err := json.Marshal(cam.Controls)
	if err != nil {
		return err
	}
	tJSON, err := json.Marshal(cam.TimelapseConfig)
	if err != nil {
		return err
	}

	res, err := s.writer.ExecContext(ctx, `
		UPDATE cameras
		SET name = ?, mode = ?, profile_json = ?, controls_json = ?, timelapse_config_json = ?
		WHERE id = ?
	`, cam.Name, string(cam.Mode), string(pJSON), string(cJSON), string(tJSON), cam.ID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateCameraTokenHash rotates the stored bearer token hash for a camera.
func (s *Store) UpdateCameraTokenHash(ctx context.Context, id, newHash string) error {
	if strings.TrimSpace(newHash) == "" {
		return errors.New("camera tokenHash must not be empty")
	}
	res, err := s.writer.ExecContext(ctx, `UPDATE cameras SET token_hash = ? WHERE id = ?`, newHash, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// TouchCameraLastSeen records the latest heartbeat timestamp for a camera.
func (s *Store) TouchCameraLastSeen(ctx context.Context, id string, at time.Time) error {
	_, err := s.writer.ExecContext(ctx, `UPDATE cameras SET last_seen_at = ? WHERE id = ?`, formatTime(at), id)
	return err
}

// DeleteCamera deletes a camera record (cascading media_items).
func (s *Store) DeleteCamera(ctx context.Context, id string) error {
	res, err := s.writer.ExecContext(ctx, `DELETE FROM cameras WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteCameraReturningMediaKeys atomically collects all remaining media object/thumb keys
// for camera id and deletes the camera row (cascading media_items) in one writer transaction.
func (s *Store) DeleteCameraReturningMediaKeys(ctx context.Context, id string) ([]MediaObjectKeys, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin delete camera tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT object_key, thumb_key
		FROM media_items
		WHERE camera_id = ?
		ORDER BY created_at ASC
	`, id)
	if err != nil {
		return nil, fmt.Errorf("list camera media keys in delete tx: %w", err)
	}
	keys := make([]MediaObjectKeys, 0)
	for rows.Next() {
		var k MediaObjectKeys
		if err := rows.Scan(&k.ObjectKey, &k.ThumbKey); err != nil {
			_ = rows.Close()
			return nil, err
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	res, err := tx.ExecContext(ctx, `DELETE FROM cameras WHERE id = ?`, id)
	if err != nil {
		return nil, fmt.Errorf("delete camera: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, ErrNotFound
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit delete camera tx: %w", err)
	}
	return keys, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanCamera(r rowScanner) (Camera, error) {
	var cam Camera
	var mode, pJSON, cJSON, tJSON, created string
	var lastSeen sql.NullString

	err := r.Scan(&cam.ID, &cam.Slug, &cam.Name, &cam.TokenHash, &mode, &pJSON, &cJSON, &tJSON, &lastSeen, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Camera{}, ErrNotFound
	}
	if err != nil {
		return Camera{}, err
	}
	cam.Mode = protocol.StreamMode(mode)
	if err := json.Unmarshal([]byte(pJSON), &cam.Profile); err != nil {
		return Camera{}, fmt.Errorf("unmarshal camera profile: %w", err)
	}
	if err := json.Unmarshal([]byte(cJSON), &cam.Controls); err != nil {
		return Camera{}, fmt.Errorf("unmarshal camera controls: %w", err)
	}
	if err := json.Unmarshal([]byte(tJSON), &cam.TimelapseConfig); err != nil {
		return Camera{}, fmt.Errorf("unmarshal camera timelapse_config: %w", err)
	}
	cam.CreatedAt = parseTime(created)
	if lastSeen.Valid && lastSeen.String != "" {
		t := parseTime(lastSeen.String)
		cam.LastSeenAt = &t
	}
	return cam, nil
}
