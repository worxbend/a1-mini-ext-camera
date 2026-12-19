package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/alerts"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
)

func (s *Server) handleListAlertChannels(w http.ResponseWriter, r *http.Request) {
	channels, err := s.deps.Store.ListAlertChannels(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "list alert channels failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"channels": channels})
}

func (s *Server) handleCreateAlertChannel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Kind    string          `json:"kind"`
		Name    string          `json:"name"`
		Config  json.RawMessage `json:"config"`
		Enabled *bool           `json:"enabled"`
	}
	if !decodeJSON(w, r, &req, 32<<10) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "channel name is required"})
		return
	}
	cfgStr := string(req.Config)
	if err := alerts.ValidateChannelConfig(req.Kind, cfgStr); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	ch, err := s.deps.Store.CreateAlertChannel(r.Context(), store.AlertChannel{
		Kind:       req.Kind,
		Name:       name,
		ConfigJSON: cfgStr,
		Enabled:    enabled,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "create alert channel failed"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"channel": ch})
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

	var req struct {
		Name    *string         `json:"name"`
		Config  json.RawMessage `json:"config"`
		Enabled *bool           `json:"enabled"`
	}
	if !decodeJSON(w, r, &req, 32<<10) {
		return
	}
	if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
		ch.Name = strings.TrimSpace(*req.Name)
	}
	if len(req.Config) > 0 {
		if err := alerts.ValidateChannelConfig(ch.Kind, string(req.Config)); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		ch.ConfigJSON = string(req.Config)
	}
	if req.Enabled != nil {
		ch.Enabled = *req.Enabled
	}

	if err := s.deps.Store.UpdateAlertChannel(r.Context(), ch); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "update alert channel failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"channel": ch})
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
	if err := s.deps.Alerts.SendTest(r.Context(), r.PathValue("id")); errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "alert channel not found"})
		return
	} else if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "sent"})
}

func (s *Server) handleListAlertEvents(w http.ResponseWriter, r *http.Request) {
	events, err := s.deps.Store.ListAlertEvents(r.Context(), 50)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "list alert events failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}
