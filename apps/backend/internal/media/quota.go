package media

import (
	"context"
	"fmt"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

// DeleteMedia removes both the remote object(s) in MediaStore and the SQLite metadata row.
func (m *Manager) DeleteMedia(ctx context.Context, id string) error {
	item, err := m.store.GetMediaItem(ctx, id)
	if err != nil {
		return err
	}
	if err := m.mediaStore.Delete(ctx, item.ObjectKey); err != nil {
		return fmt.Errorf("delete object %q: %w", item.ObjectKey, err)
	}
	if item.ThumbKey != "" && item.ThumbKey != item.ObjectKey {
		_ = m.mediaStore.Delete(ctx, item.ThumbKey)
	}
	if err := m.store.DeleteMediaItem(ctx, id); err != nil {
		return err
	}
	m.hub.Broadcast(protocol.BrowserEvent{
		Type:      protocol.BrowserEventMediaDeleted,
		CameraID:  item.CameraID,
		Timestamp: time.Now().UTC(),
		Payload:   map[string]string{"id": id},
	})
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
	var quotaAlertMsg string

	m.quotaMu.Lock()
	total, err := m.store.TotalMediaBytes(ctx)
	if err != nil {
		m.quotaMu.Unlock()
		return
	}

	if m.alerts != nil && m.quotaBytes > 0 {
		thresholdPct := 90.0
		enabled := true
		if rule, rErr := m.alerts.GetRule(ctx, protocol.AlertRuleQuotaWarn); rErr == nil {
			enabled = rule.Enabled
			if rule.ThresholdValue != nil {
				thresholdPct = *rule.ThresholdValue
			}
		}
		usedPct := (float64(total) / float64(m.quotaBytes)) * 100.0
		if enabled && usedPct >= thresholdPct {
			quotaAlertMsg = fmt.Sprintf("Object Storage usage reached %.1f%% (%.2f GB of %.2f GB quota)",
				usedPct, float64(total)/(1<<30), float64(m.quotaBytes)/(1<<30))
		}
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
				m.logger.Warn("quota prune delete failed", "id", item.ID, "error", err)
				continue
			}
			total -= item.SizeBytes
			deletedAny = true
		}
		if !deletedAny {
			break
		}
	}
	m.quotaMu.Unlock()

	if quotaAlertMsg != "" && m.alerts != nil {
		_, _ = m.alerts.FireRuleAsync(ctx, "", protocol.AlertRuleQuotaWarn, "quota_warn", quotaAlertMsg)
	}
}
