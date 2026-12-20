package mediamtx

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSetRecordingDirectPatch200(t *testing.T) {
	t.Parallel()

	var patchHits, addHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "internal" || pass != "secret-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v3/config/paths/patch/cam_a1mini":
			patchHits.Add(1)
			w.WriteHeader(http.StatusOK)
		case "/v3/config/paths/add/cam_a1mini":
			addHits.Add(1)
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
	if patchHits.Load() != 1 || addHits.Load() != 0 {
		t.Fatalf("patch=%d add=%d, want 1 and 0", patchHits.Load(), addHits.Load())
	}
}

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

func TestSetRecordingDisabled404NoOp(t *testing.T) {
	t.Parallel()

	var patchHits, addHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v3/config/paths/patch/cam_a1mini":
			patchHits.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case "/v3/config/paths/add/cam_a1mini":
			addHits.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "secret-tok")
	if err := client.SetRecording(context.Background(), "cam_a1mini", false); err != nil {
		t.Fatalf("SetRecording(false) on 404 should succeed: %v", err)
	}
	if patchHits.Load() != 1 || addHits.Load() != 0 {
		t.Fatalf("expected 1 patch and 0 add calls, got patch=%d add=%d", patchHits.Load(), addHits.Load())
	}
}

func TestSetRecording404ConflictRetriesPatchOnce(t *testing.T) {
	t.Parallel()

	for _, raceCode := range []int{http.StatusConflict, http.StatusBadRequest} {
		raceCode := raceCode
		t.Run(http.StatusText(raceCode), func(t *testing.T) {
			t.Parallel()
			var patchHits, addHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v3/config/paths/patch/cam_a1mini":
					if patchHits.Add(1) == 1 {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					w.WriteHeader(http.StatusOK)
				case "/v3/config/paths/add/cam_a1mini":
					addHits.Add(1)
					w.WriteHeader(raceCode)
				default:
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()

			client := NewClient(srv.URL, "secret-tok")
			if err := client.SetRecording(context.Background(), "cam_a1mini", true); err != nil {
				t.Fatalf("SetRecording retry failed: %v", err)
			}
			if patchHits.Load() != 2 || addHits.Load() != 1 {
				t.Fatalf("patch=%d add=%d, want 2 and 1", patchHits.Load(), addHits.Load())
			}
		})
	}
}

func TestSetRecordingValidationAndErrorPaths(t *testing.T) {
	t.Parallel()

	// Empty baseURL returns explicit error.
	if err := NewClient("", "tok").SetRecording(context.Background(), "cam_a1mini", true); err == nil {
		t.Fatal("expected error when baseURL is empty")
	}

	// Invalid stream paths rejected before network call.
	client := NewClient("http://127.0.0.1:1", "tok")
	for _, badPath := range []string{"", " ", ".", "..", "cam a1", "cam/a1", "../etc", "cam..a1", "cam?x=1", "cam#frag", "cam%2f1"} {
		if err := client.SetRecording(context.Background(), badPath, true); err == nil {
			t.Fatalf("expected invalid path %q to be rejected", badPath)
		}
	}

	// Redirect rejected.
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/other", http.StatusFound)
	}))
	defer redirectSrv.Close()
	if err := NewClient(redirectSrv.URL, "tok").SetRecording(context.Background(), "cam_a1mini", true); err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("expected redirect rejection error, got %v", err)
	}

	// Non-2xx returns error.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("internal boom"))
	}))
	defer errSrv.Close()
	if err := NewClient(errSrv.URL, "tok").SetRecording(context.Background(), "cam_a1mini", true); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("expected 500 error, got %v", err)
	}

	// Context cancellation.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := NewClient(errSrv.URL, "tok").SetRecording(cancelCtx, "cam_a1mini", true); err == nil {
		t.Fatal("expected context cancellation error")
	}
}

func TestSetRecordingPreservesAdd400WhenRetryPatchReturns404(t *testing.T) {
	t.Parallel()

	var patchHits, addHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v3/config/paths/patch/cam_a1mini":
			patchHits.Add(1)
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("path not found"))
		case "/v3/config/paths/add/cam_a1mini":
			addHits.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("invalid record option"))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	err := NewClient(srv.URL, "secret-tok").SetRecording(context.Background(), "cam_a1mini", true)
	if err == nil {
		t.Fatal("expected error from failed add + 404 retry patch")
	}
	if !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "invalid record option") {
		t.Fatalf("expected original 400 add error preserved, got: %v", err)
	}
	if patchHits.Load() != 2 || addHits.Load() != 1 {
		t.Fatalf("patch=%d add=%d, want 2 and 1", patchHits.Load(), addHits.Load())
	}
}
