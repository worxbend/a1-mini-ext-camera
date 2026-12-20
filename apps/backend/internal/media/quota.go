package media

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/storage"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

// DeleteMedia removes both the remote object(s) in MediaStore and the SQLite metadata row.
func (m *Manager) DeleteMedia(ctx context.Context, id string) error {
	item, err := m.store.GetMediaItem(ctx, id)
	if err != nil {
		return err
	}
	if err := m.mediaStore.Delete(ctx, item.ObjectKey); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return fmt.Errorf("delete object %q: %w", item.ObjectKey, err)
	}
	if item.ThumbKey != "" && item.ThumbKey != item.ObjectKey {
		if err := m.mediaStore.Delete(ctx, item.ThumbKey); err != nil && !errors.Is(err, storage.ErrNotFound) {
			m.logger.Warn("delete media thumbnail failed", "id", id, "thumb_key", item.ThumbKey, "error", err)
		}
	}
	if err := m.store.DeleteMediaItem(ctx, id); err != nil {
		return err
	}
	if m.hub != nil {
		m.hub.Broadcast(protocol.BrowserEvent{
			Type:      protocol.BrowserEventMediaDeleted,
			CameraID:  item.CameraID,
			Timestamp: time.Now().UTC(),
			Payload:   map[string]string{"id": id},
		})
	}
	return nil
}

func (m *Manager) triggerAsyncQuota() {
	if !m.beginWork() {
		return
	}
	go func() {
		defer m.wg.Done()
		m.EnforceQuota(m.workCtx)
	}()
}

// EnforceQuota prunes oldest non-pinned media items until TotalMediaBytes <= QuotaBytes.
func (m *Manager) EnforceQuota(ctx context.Context) {
	m.quotaMu.Lock()
	total, err := m.store.TotalMediaBytes(ctx)
	if err != nil {
		m.quotaMu.Unlock()
		return
	}

	for total > m.quotaBytes {
		if ctx.Err() != nil {
			break
		}
		candidates, err := m.store.ListUnpinnedOldest(ctx, 20)
		if err != nil || len(candidates) == 0 {
			break
		}
		deletedAny := false
		for _, item := range candidates {
			if ctx.Err() != nil || total <= m.quotaBytes {
				break
			}
			if err := m.DeleteMedia(ctx, item.ID); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					total -= item.SizeBytes
					if total < 0 {
						total = 0
					}
					deletedAny = true
					continue
				}
				m.logger.Warn("quota prune delete failed", "id", item.ID, "error", err)
				continue
			}
			total -= item.SizeBytes
			if total < 0 {
				total = 0
			}
			deletedAny = true
		}
		if !deletedAny {
			break
		}
	}
	postPruneTotal := total
	m.quotaMu.Unlock()

	if m.alerts != nil && m.quotaBytes > 0 {
		usedPct := (float64(postPruneTotal) / float64(m.quotaBytes)) * 100.0
		msg := fmt.Sprintf("Object Storage usage reached %.1f%% (%.2f GB of %.2f GB quota)",
			usedPct, float64(postPruneTotal)/(1<<30), float64(m.quotaBytes)/(1<<30))
		if _, err := m.alerts.FireThresholdRuleAsync(ctx, "", protocol.AlertRuleQuotaWarn, "quota_warn", usedPct, msg); err != nil && !errors.Is(err, context.Canceled) {
			m.logger.Warn("quota_warn alert dispatch failed", "error", err)
		}
	}
}
