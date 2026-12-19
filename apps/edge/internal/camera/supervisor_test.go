package camera

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

func TestBuildArgsNeverPassesTransposeRotationToRpicam(t *testing.T) {
	t.Parallel()

	prof, _ := protocol.PresetProfile("1080p15")
	args90 := BuildRpicamVidArgs(prof, protocol.CameraControls{RotationDeg: 90, HFlip: true, AWB: "auto"})
	rotIdx := slices.Index(args90, "--rotation")
	if rotIdx < 0 || args90[rotIdx+1] != "0" {
		t.Fatalf("expected --rotation 0 for 90-deg viewer rotation, got args=%v", args90)
	}
	if !slices.Contains(args90, "--hflip") {
		t.Fatalf("expected --hflip in args: %v", args90)
	}

	args180 := BuildRpicamVidArgs(prof, protocol.CameraControls{RotationDeg: 180})
	rotIdx = slices.Index(args180, "--rotation")
	if rotIdx < 0 || args180[rotIdx+1] != "180" {
		t.Fatalf("expected --rotation 180 for 180-deg ISP rotation, got args=%v", args180)
	}

	srtURL, err := BuildSRTURL(protocol.StartStreamCommand{
		SRTAddress:    "cam.example.com:8890",
		StreamPath:    "cam_a1mini",
		PublishUser:   "edge",
		PublishToken:  "tok123",
		SRTPassphrase: "example-srt-passphrase",
	})
	if err != nil {
		t.Fatalf("BuildSRTURL failed: %v", err)
	}
	if !strings.HasPrefix(srtURL, "srt://cam.example.com:8890?") || !strings.Contains(srtURL, "passphrase=example-srt-passphrase") {
		t.Fatalf("unexpected srtURL: %s", srtURL)
	}
}

func TestSingleCSIOwnerRejectsStillWhileStreaming(t *testing.T) {
	t.Parallel()

	sup := NewSupervisor("rpicam-vid", "rpicam-still", "ffmpeg", slog.New(slog.NewTextHandler(io.Discard, nil)))
	sup.mu.Lock()
	sup.streaming = true
	sup.mu.Unlock()

	_, err := sup.CaptureStill(context.Background(), protocol.CameraControls{})
	if !errors.Is(err, ErrBusyStreaming) {
		t.Fatalf("expected ErrBusyStreaming while live streaming, got %v", err)
	}
}
