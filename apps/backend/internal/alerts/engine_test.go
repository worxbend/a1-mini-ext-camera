package alerts

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
)

func TestAlertDeliveryAndCooldownDedupe(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "alerts.db"))
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	var webhookHits atomic.Int32
	var validSig atomic.Bool
	secret := "super-secret-hmac"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/hook" {
			mac := hmac.New(sha256.New, []byte(secret))
			mac.Write(body)
			want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
			if r.Header.Get("X-A1Cam-Signature") == want {
				validSig.Store(true)
			}
			webhookHits.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfgJSON, _ := json.Marshal(WebhookConfig{URL: srv.URL + "/hook", Secret: secret})
	ch, err := st.CreateAlertChannel(ctx, store.AlertChannel{
		Kind: "webhook", Name: "Signed Hook", ConfigJSON: string(cfgJSON), Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateAlertChannel: %v", err)
	}

	eng := NewEngine(st, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)

	sent, err := eng.Fire(ctx, "", "pi_overheat", "overheat:cam1", "Pi reached 75C", 10*time.Minute)
	if err != nil || !sent {
		t.Fatalf("first Fire: sent=%v err=%v", sent, err)
	}
	// Second immediate fire with same dedupe key must be suppressed by cooldown
	sent, err = eng.Fire(ctx, "", "pi_overheat", "overheat:cam1", "Pi reached 76C", 10*time.Minute)
	if err != nil || sent {
		t.Fatalf("second Fire should be suppressed: sent=%v err=%v", sent, err)
	}

	if webhookHits.Load() != 1 || !validSig.Load() {
		t.Fatalf("webhookHits=%d validSig=%v, want 1 and true", webhookHits.Load(), validSig.Load())
	}

	// SendTest bypasses cooldown
	if err := eng.SendTest(ctx, ch.ID); err != nil {
		t.Fatalf("SendTest failed: %v", err)
	}
	if webhookHits.Load() != 2 {
		t.Fatalf("webhookHits after SendTest = %d, want 2", webhookHits.Load())
	}
}
