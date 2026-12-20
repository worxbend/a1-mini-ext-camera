package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// MediaItem tracks a durable snapshot, recorded H.264 clip, or timelapse stored in MediaStore.
type MediaItem struct {
	ID          string    `json:"id"`
	CameraID    string    `json:"camera_id"`
	Kind        string    `json:"kind"` // snapshot | recording | timelapse
	Title       string    `json:"title"`
	ObjectKey   string    `json:"object_key"`
	ThumbKey    string    `json:"thumb_key,omitempty"`
	ContentType string    `json:"content_type"`
	SizeBytes   int64     `json:"size_bytes"`
	DurationSec int       `json:"duration_sec"`
	Pinned      bool      `json:"pinned"`
	MetaJSON    string    `json:"meta_json,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// MediaObjectKeys holds durable object keys associated with a media item.
type MediaObjectKeys struct {
	ObjectKey string
	ThumbKey  string
}

// MediaKindStat summarizes item counts and byte totals for a single media kind.
type MediaKindStat struct {
	Count int64 `json:"count"`
	Bytes int64 `json:"bytes"`
}

// MediaFilter narrows ListMediaItems queries.
type MediaFilter struct {
	CameraID   string
	Kind       string
	PinnedOnly bool
	Limit      int
}

// CreateMediaItem inserts a newly uploaded media item into SQLite.
func (s *Store) CreateMediaItem(ctx context.Context, item MediaItem) (MediaItem, error) {
	if item.ID == "" {
		item.ID = uuid.NewString()
	}
	if item.CreatedAt.IsZero() {
		item.CreatedAt = time.Now().UTC()
	}
	if item.MetaJSON == "" {
		item.MetaJSON = "{}"
	}
	pinnedInt := 0
	if item.Pinned {
		pinnedInt = 1
	}

	_, err := s.writer.ExecContext(ctx, `
		INSERT INTO media_items(id, camera_id, kind, title, object_key, thumb_key, content_type, size_bytes, duration_sec, pinned, meta_json, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, item.ID, item.CameraID, item.Kind, item.Title, item.ObjectKey, item.ThumbKey, item.ContentType, item.SizeBytes, item.DurationSec, pinnedInt, item.MetaJSON, formatTime(item.CreatedAt))
	if err != nil {
		return MediaItem{}, err
	}
	return item, nil
}

// ListMediaItems returns matching media items newest-first.
func (s *Store) ListMediaItems(ctx context.Context, f MediaFilter) ([]MediaItem, error) {
	var conds []string
	var args []any
	if f.CameraID != "" {
		conds = append(conds, "camera_id = ?")
		args = append(args, f.CameraID)
	}
	if f.Kind != "" {
		conds = append(conds, "kind = ?")
		args = append(args, f.Kind)
	}
	if f.PinnedOnly {
		conds = append(conds, "pinned = 1")
	}
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}

	query := `SELECT id, camera_id, kind, title, object_key, thumb_key, content_type, size_bytes, duration_sec, pinned, meta_json, created_at FROM media_items`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY created_at DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]MediaItem, 0)
	for rows.Next() {
		item, err := scanMediaItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// ListCameraMediaKeys returns every (object_key, thumb_key) pair for cameraID with no UI row limit.
func (s *Store) ListCameraMediaKeys(ctx context.Context, cameraID string) ([]MediaObjectKeys, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT object_key, thumb_key
		FROM media_items
		WHERE camera_id = ?
		ORDER BY created_at ASC
	`, cameraID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]MediaObjectKeys, 0)
	for rows.Next() {
		var k MediaObjectKeys
		if err := rows.Scan(&k.ObjectKey, &k.ThumbKey); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// GetMediaItem fetches a single media item by ID.
func (s *Store) GetMediaItem(ctx context.Context, id string) (MediaItem, error) {
	row := s.reader.QueryRowContext(ctx, `
		SELECT id, camera_id, kind, title, object_key, thumb_key, content_type, size_bytes, duration_sec, pinned, meta_json, created_at
		FROM media_items WHERE id = ?
	`, id)
	return scanMediaItem(row)
}

// UpdateMediaItem atomically updates title and/or pinned state on the writer connection.
func (s *Store) UpdateMediaItem(ctx context.Context, id, title string, pinned bool) (MediaItem, error) {
	pinnedInt := 0
	if pinned {
		pinnedInt = 1
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return MediaItem{}, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `UPDATE media_items SET title = ?, pinned = ? WHERE id = ?`, title, pinnedInt, id)
	if err != nil {
		return MediaItem{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return MediaItem{}, err
	}
	if n == 0 {
		return MediaItem{}, ErrNotFound
	}

	item, err := scanMediaItem(tx.QueryRowContext(ctx, `
		SELECT id, camera_id, kind, title, object_key, thumb_key, content_type, size_bytes, duration_sec, pinned, meta_json, created_at
		FROM media_items WHERE id = ?
	`, id))
	if err != nil {
		return MediaItem{}, err
	}
	if err := tx.Commit(); err != nil {
		return MediaItem{}, err
	}
	return item, nil
}

// DeleteMediaItem deletes a media item row by ID.
func (s *Store) DeleteMediaItem(ctx context.Context, id string) error {
	res, err := s.writer.ExecContext(ctx, `DELETE FROM media_items WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// TotalMediaBytes returns the sum of size_bytes across all tracked media items.
func (s *Store) TotalMediaBytes(ctx context.Context) (int64, error) {
	var total sql.NullInt64
	err := s.reader.QueryRowContext(ctx, `SELECT SUM(size_bytes) FROM media_items`).Scan(&total)
	if err != nil {
		return 0, err
	}
	return total.Int64, nil
}

// MediaKindStats returns per-kind item counts and byte totals across all media items.
func (s *Store) MediaKindStats(ctx context.Context) (map[string]MediaKindStat, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT kind, COUNT(*), COALESCE(SUM(size_bytes), 0)
		FROM media_items
		GROUP BY kind
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	stats := make(map[string]MediaKindStat)
	for rows.Next() {
		var kind string
		var st MediaKindStat
		if err := rows.Scan(&kind, &st.Count, &st.Bytes); err != nil {
			return nil, err
		}
		stats[kind] = st
	}
	return stats, rows.Err()
}

// ListUnpinnedOldest returns oldest unpinned media items for FIFO quota pruning.
func (s *Store) ListUnpinnedOldest(ctx context.Context, limit int) ([]MediaItem, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, camera_id, kind, title, object_key, thumb_key, content_type, size_bytes, duration_sec, pinned, meta_json, created_at
		FROM media_items
		WHERE pinned = 0
		ORDER BY created_at ASC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]MediaItem, 0)
	for rows.Next() {
		item, err := scanMediaItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func scanMediaItem(r rowScanner) (MediaItem, error) {
	var item MediaItem
	var pinnedInt int
	var created string
	err := r.Scan(
		&item.ID, &item.CameraID, &item.Kind, &item.Title,
		&item.ObjectKey, &item.ThumbKey, &item.ContentType,
		&item.SizeBytes, &item.DurationSec, &pinnedInt, &item.MetaJSON, &created,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return MediaItem{}, ErrNotFound
	}
	if err != nil {
		return MediaItem{}, err
	}
	item.Pinned = pinnedInt != 0
	item.CreatedAt = parseTime(created)
	return item, nil
}
