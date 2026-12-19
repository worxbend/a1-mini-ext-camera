package bambu

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/config"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

func TestHandleReportBytesMergesPartialDeltasAndThrottles(t *testing.T) {
	t.Parallel()

	var emitted []protocol.PrinterState
	client := NewClient(config.PrinterConfig{Enabled: true}, slog.New(slog.NewTextHandler(io.Discard, nil)), func(st protocol.PrinterState) {
		emitted = append(emitted, st)
	})

	t0 := time.Date(2026, time.December, 20, 2, 0, 0, 0, time.UTC)
	client.HandleReportBytes([]byte(`{"print":{"gcode_state":"RUNNING","subtask_name":"case.3mf","layer_num":1,"total_layer_num":100,"nozzle_temper":215.2,"bed_temper":60.0}}`), t0)

	// Temperature-only tick 200ms later should be throttled
	if client.HandleReportBytes([]byte(`{"print":{"nozzle_temper":216.0}}`), t0.Add(200*time.Millisecond)) {
		t.Fatal("expected non-transition delta within 1s to be throttled")
	}

	// Layer advance 300ms later MUST emit immediately and preserve subtask_name + updated nozzle temp
	if !client.HandleReportBytes([]byte(`{"print":{"layer_num":2}}`), t0.Add(300*time.Millisecond)) {
		t.Fatal("expected layer transition to emit immediately")
	}

	if len(emitted) != 2 {
		t.Fatalf("emitted count = %d, want 2", len(emitted))
	}
	last := emitted[1]
	if last.SubtaskName != "case.3mf" || last.LayerNum != 2 || last.NozzleTempC != 216.0 || last.BedTempC != 60.0 {
		t.Fatalf("unexpected merged state: %+v", last)
	}
}

func TestVerifyLeafCertSHA256(t *testing.T) {
	t.Parallel()

	raw := []byte("fake-der-certificate-bytes")
	sum := sha256.Sum256(raw)
	goodHex := hex.EncodeToString(sum[:])

	if err := VerifyLeafCertSHA256([][]byte{raw}, goodHex); err != nil {
		t.Fatalf("expected matching fingerprint to pass: %v", err)
	}
	if err := VerifyLeafCertSHA256([][]byte{raw}, "0000000000000000000000000000000000000000000000000000000000000000"); err == nil {
		t.Fatal("expected mismatched fingerprint to fail")
	}
}
