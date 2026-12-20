package httpapi

import (
	"bytes"
	"errors"
	"net/http"
	"strings"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/alerts"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

func toAlertChannelView(ch store.AlertChannel) protocol.AlertChannelView {
	return protocol.AlertChannelView{
		ID:            ch.ID,
		Kind:          protocol.AlertChannelKind(ch.Kind),
		Name:          ch.Name,
		Enabled:       ch.Enabled,
		ConfigSummary: alerts.RedactChannelConfig(ch.Kind, ch.ConfigJSON),
		CreatedAt:     ch.CreatedAt,
	}
}

func toAlertRuleView(r store.AlertRule) protocol.AlertRule {
	return protocol.AlertRule{
		RuleKey:        protocol.AlertRuleKey(r.RuleKey),
		Enabled:        r.Enabled,
		ThresholdValue: r.ThresholdValue,
		CooldownSec:    r.CooldownSec,
		UpdatedAt:      r.UpdatedAt,
	}
}

func (s *Server) handleListAlertChannels(w http.ResponseWriter, r *http.Request) {
	channels, err := s.deps.Store.ListAlertChannels(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "list alert channels failed"})
		return
	}
	views := make([]protocol.AlertChannelView, 0, len(channels))
	for _, ch := range channels {
		views = append(views, toAlertChannelView(ch))
	}
	writeJSON(w, http.StatusOK, map[string]any{"channels": views})
}

func (s *Server) handleCreateAlertChannel(w http.ResponseWriter, r *http.Request) {
	var req protocol.CreateAlertChannelRequest
	if !decodeJSON(w, r, &req, 32<<10) {
		return
	}
	if err := req.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	name := strings.TrimSpace(req.Name)
	cfgStr := string(bytes.TrimSpace(req.Config))
	if err := alerts.ValidateChannelConfig(string(req.Kind), cfgStr); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	ch, err := s.deps.Store.CreateAlertChannel(r.Context(), store.AlertChannel{
		Kind:       string(req.Kind),
		Name:       name,
		ConfigJSON: cfgStr,
		Enabled:    enabled,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "create alert channel failed"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"channel": toAlertChannelView(ch)})
}

func (s *Server) handleUpdateAlertChannel(w http.ResponseWriter, r *http.Request) {
	ch, err := s.deps.Store.GetAlertChannel(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "alert channel not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load alert channel failed"})
		return
	}

	var req protocol.UpdateAlertChannelRequest
	if !decodeJSON(w, r, &req, 32<<10) {
		return
	}
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" || len(name) > 100 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "channel name must be 1..100 characters"})
			return
		}
		ch.Name = name
	}

	trimmedCfg := bytes.TrimSpace(req.Config)
	if len(trimmedCfg) > 0 && !bytes.Equal(trimmedCfg, []byte("null")) {
		merged, err := alerts.MergeChannelConfig(ch.Kind, ch.ConfigJSON, trimmedCfg)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		ch.ConfigJSON = merged
	}

	if req.Enabled != nil {
		ch.Enabled = *req.Enabled
	}

	if err := s.deps.Store.UpdateAlertChannel(r.Context(), ch); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "update alert channel failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"channel": toAlertChannelView(ch)})
}

func (s *Server) handleDeleteAlertChannel(w http.ResponseWriter, r *http.Request) {
	if err := s.deps.Store.DeleteAlertChannel(r.Context(), r.PathValue("id")); errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "alert channel not found"})
		return
	} else if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "delete alert channel failed"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTestAlertChannel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.deps.Alerts.SendTest(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "alert channel not found"})
		return
	} else if err != nil {
		s.deps.Logger.Warn("test alert delivery failed", "channel_id", id, "error", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "alert delivery failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "sent"})
}

func (s *Server) handleListAlertRules(w http.ResponseWriter, r *http.Request) {
	rules, err := s.deps.Store.ListAlertRules(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "list alert rules failed"})
		return
	}
	views := make([]protocol.AlertRule, 0, len(rules))
	for _, rule := range rules {
		views = append(views, toAlertRuleView(rule))
	}
	writeJSON(w, http.StatusOK, map[string]any{"rules": views})
}

func (s *Server) handleUpdateAlertRule(w http.ResponseWriter, r *http.Request) {
	ruleKey := protocol.AlertRuleKey(r.PathValue("rule_key"))
	if err := ruleKey.Validate(); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "alert rule not found"})
		return
	}
	existing, err := s.deps.Store.GetAlertRule(r.Context(), string(ruleKey))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "alert rule not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load alert rule failed"})
		return
	}

	var req protocol.UpdateAlertRuleRequest
	if !decodeJSON(w, r, &req, 16<<10) {
		return
	}
	if err := req.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	if req.Enabled != nil {
		existing.Enabled = *req.Enabled
	}
	if req.ThresholdValue != nil {
		v := *req.ThresholdValue
		existing.ThresholdValue = &v
	}
	if req.CooldownSec != nil {
		existing.CooldownSec = *req.CooldownSec
	}

	updated, err := s.deps.Store.UpdateAlertRule(r.Context(), existing)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "update alert rule failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rule": toAlertRuleView(updated)})
}

func (s *Server) handleListAlertEvents(w http.ResponseWriter, r *http.Request) {
	events, err := s.deps.Store.ListAlertEvents(r.Context(), 50)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "list alert events failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}
