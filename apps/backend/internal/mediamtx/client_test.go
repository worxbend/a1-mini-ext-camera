package mediamtx

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSetRecordingFallsBackToAddOn404(t *testing.T) {
	t.Parallel()

	var patchSeen, addSeen bool
	var gotRecord bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "internal" || pass != "secret-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var payload map[string]bool
		_ = json.NewDecoder(r.Body).Decode(&payload)
		switch r.URL.Path {
		case "/v3/config/paths/patch/cam_a1mini":
			patchSeen = true
			w.WriteHeader(http.StatusNotFound)
		case "/v3/config/paths/add/cam_a1mini":
			addSeen = true
			gotRecord = payload["record"]
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "secret-tok")
	if err := client.SetRecording(context.Background(), "cam_a1mini", true); err != nil {
		t.Fatalf("SetRecording failed: %v", err)
	}
	if !patchSeen || !addSeen || !gotRecord {
		t.Fatalf("unexpected api calls: patch=%v add=%v record=%v", patchSeen, addSeen, gotRecord)
	}
}
