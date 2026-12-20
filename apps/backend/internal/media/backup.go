package media

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/storage"
)

// RunDailyBackup creates a consistent zstd-compressed SQLite backup, uploads it to MediaStore,
// and prunes older backups past BackupKeepDays while always retaining at least the newest backup.
func (m *Manager) RunDailyBackup(ctx context.Context) error {
	if !m.beginWork() {
		return fmt.Errorf("media manager is shutting down")
	}
	defer m.wg.Done()

	workCtx, cancelWork := m.bindWorkContext(ctx)
	defer cancelWork()

	tmpDir, err := m.tmpDir()
	if err != nil {
		return fmt.Errorf("create backup tmp dir: %w", err)
	}
	now := time.Now().UTC()
	tmpPath := filepath.Join(tmpDir, fmt.Sprintf("backup-%d.db.zst", now.UnixNano()))
	defer func() { _ = os.Remove(tmpPath) }()

	size, err := m.store.BackupZstd(workCtx, tmpPath)
	if err != nil {
		return err
	}
	f, err := os.Open(tmpPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	key := storage.BuildBackupKey(m.keyPrefix, now)
	if err := m.mediaStore.Put(workCtx, key, f, size, "application/zstd"); err != nil {
		return fmt.Errorf("upload sqlite backup %q: %w", key, err)
	}
	m.logger.Info("uploaded daily SQLite backup", "key", key, "size_bytes", size)

	if err := m.pruneOldBackups(workCtx, now); err != nil {
		m.logger.Warn("prune old sqlite backups failed", "error", err)
	}
	return nil
}

func (m *Manager) pruneOldBackups(ctx context.Context, now time.Time) error {
	if m.backupKeepDays <= 0 {
		return nil
	}
	prefix := storage.BuildBackupPrefix(m.keyPrefix)
	objects, err := m.mediaStore.List(ctx, prefix)
	if err != nil {
		return err
	}

	type datedBackup struct {
		obj storage.ObjectMeta
		ts  time.Time
	}
	dated := make([]datedBackup, 0, len(objects))
	for _, obj := range objects {
		ts, ok := parseBackupTimestamp(obj.Key)
		if !ok {
			continue
		}
		dated = append(dated, datedBackup{
			obj: obj,
			ts:  ts,
		})
	}
	if len(dated) <= 1 {
		return nil
	}

	// Sort newest-first so index 0 is always retained.
	sort.Slice(dated, func(i, j int) bool {
		if !dated[i].ts.Equal(dated[j].ts) {
			return dated[i].ts.After(dated[j].ts)
		}
		return dated[i].obj.Key > dated[j].obj.Key
	})

	todayUTC := now.UTC().Truncate(24 * time.Hour)
	cutoff := todayUTC.AddDate(0, 0, -(m.backupKeepDays - 1))
	for _, b := range dated[1:] {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if b.ts.Before(cutoff) {
			if err := m.mediaStore.Delete(ctx, b.obj.Key); err != nil && !errors.Is(err, storage.ErrNotFound) {
				m.logger.Warn("delete expired sqlite backup failed", "key", b.obj.Key, "error", err)
			}
		}
	}
	return nil
}

func parseBackupTimestamp(key string) (time.Time, bool) {
	base := path.Base(key)
	if !strings.HasPrefix(base, "a1cam-") || !strings.HasSuffix(base, ".db.zst") {
		return time.Time{}, false
	}
	dateStr := strings.TrimSuffix(strings.TrimPrefix(base, "a1cam-"), ".db.zst")
	parsed, err := time.Parse("2006-01-02", dateStr)
	if err != nil || parsed.IsZero() {
		return time.Time{}, false
	}
	return parsed.UTC(), true
}
