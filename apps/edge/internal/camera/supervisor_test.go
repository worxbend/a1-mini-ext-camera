package camera

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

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

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("write script %s: %v", name, err)
	}
	return p
}

func waitForPIDs(t *testing.T, path string, want int, timeout time.Duration) []int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			lines := strings.Fields(string(raw))
			if len(lines) >= want {
				pids := make([]int, 0, len(lines))
				ok := true
				for _, line := range lines {
					pid, err := strconv.Atoi(line)
					if err != nil || pid <= 0 {
						ok = false
						break
					}
					pids = append(pids, pid)
				}
				if ok {
					t.Cleanup(func() {
						for _, pid := range pids {
							_ = syscall.Kill(pid, syscall.SIGKILL)
						}
					})
					return pids
				}
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d PIDs in %s", want, path)
	return nil
}

func assertPIDsDead(t *testing.T, pids []int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for _, pid := range pids {
		for {
			err := syscall.Kill(pid, 0)
			if errors.Is(err, syscall.ESRCH) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("process %d still alive after teardown (kill(0) err=%v)", pid, err)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}
}

func validStreamCmd(preset string) protocol.StartStreamCommand {
	prof, ok := protocol.PresetProfile(preset)
	if !ok {
		prof, _ = protocol.PresetProfile("1080p15")
	}
	return protocol.StartStreamCommand{
		Profile:       prof,
		Controls:      protocol.CameraControls{RotationDeg: 0, AWB: "auto"},
		SRTAddress:    "127.0.0.1:8890",
		StreamPath:    "cam_a1mini",
		PublishUser:   "edge",
		PublishToken:  "super-secret-publish-token",
		SRTPassphrase: "super-secret-srt-passphrase",
	}
}

func TestStopStreamAndCancelKillGrandchildrenAndStillFlow(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	vidPIDsFile := filepath.Join(dir, "vid.pids")
	ffPIDsFile := filepath.Join(dir, "ff.pids")

	// Both rpicam-vid and ffmpeg spawn a SIGTERM-ignoring grandchild in their process group.
	vidBin := writeScript(t, dir, "fake-vid.sh", fmt.Sprintf(`
(trap '' TERM; sleep 60) &
gc=$!
printf "%%s\n%%s\n" "$$" "$gc" >> %q
sleep 60
`, vidPIDsFile))

	ffBin := writeScript(t, dir, "fake-ff.sh", fmt.Sprintf(`
(trap '' TERM; sleep 60) &
gc=$!
printf "%%s\n%%s\n" "$$" "$gc" >> %q
sleep 60
`, ffPIDsFile))

	stillBin := writeScript(t, dir, "fake-still.sh", `printf "FAKEJPEG"`)

	sup := NewSupervisor(vidBin, stillBin, ffBin, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sup.gracePeriod = 100 * time.Millisecond

	liveCh := make(chan struct{}, 1)
	idleCh := make(chan struct{}, 1)
	onState := func(st protocol.StreamStatus, _ string) {
		switch st {
		case protocol.StreamStatusLive:
			select {
			case liveCh <- struct{}{}:
			default:
			}
		case protocol.StreamStatusIdle:
			select {
			case idleCh <- struct{}{}:
			default:
			}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := sup.StartStream(ctx, validStreamCmd("1080p15"), onState); err != nil {
		t.Fatalf("StartStream failed: %v", err)
	}

	select {
	case <-liveCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for StreamStatusLive")
	}

	vidPIDs := waitForPIDs(t, vidPIDsFile, 2, 3*time.Second)
	ffPIDs := waitForPIDs(t, ffPIDsFile, 2, 3*time.Second)

	// CaptureStill must fail with ErrBusyStreaming while the real pipeline is active.
	if _, err := sup.CaptureStill(context.Background(), protocol.CameraControls{}); !errors.Is(err, ErrBusyStreaming) {
		t.Fatalf("expected ErrBusyStreaming during live stream, got %v", err)
	}

	// StopStream must reap children and SIGKILL grandchildren ignoring SIGTERM.
	sup.StopStream()
	assertPIDsDead(t, vidPIDs, 2*time.Second)
	assertPIDsDead(t, ffPIDs, 2*time.Second)
	if sup.IsStreaming() {
		t.Fatal("expected IsStreaming() == false after StopStream")
	}

	select {
	case <-idleCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StreamStatusIdle")
	}

	// CaptureStill must succeed immediately after StopStream releases CSI.
	img, err := sup.CaptureStill(context.Background(), protocol.CameraControls{})
	if err != nil {
		t.Fatalf("CaptureStill after StopStream failed: %v", err)
	}
	if string(img) != "FAKEJPEG" {
		t.Fatalf("unexpected still bytes %q", string(img))
	}

	// Also verify parent context cancellation cleans up grandchildren with zero survivors.
	_ = os.Remove(vidPIDsFile)
	_ = os.Remove(ffPIDsFile)
	ctx2, cancel2 := context.WithCancel(context.Background())
	if err := sup.StartStream(ctx2, validStreamCmd("720p24"), nil); err != nil {
		t.Fatalf("second StartStream failed: %v", err)
	}
	vidPIDs2 := waitForPIDs(t, vidPIDsFile, 2, 3*time.Second)
	ffPIDs2 := waitForPIDs(t, ffPIDsFile, 2, 3*time.Second)

	cancel2()
	sup.StopStream()
	assertPIDsDead(t, vidPIDs2, 2*time.Second)
	assertPIDsDead(t, ffPIDs2, 2*time.Second)
}

func TestCaptureStillDoesNotBlockStateReadsAndCancelsProcessGroup(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stillPIDsFile := filepath.Join(dir, "still.pids")
	stillBin := writeScript(t, dir, "slow-still.sh", fmt.Sprintf(`
(trap '' TERM; sleep 60) &
gc=$!
printf "%%s\n%%s\n" "$$" "$gc" >> %q
sleep 60
`, stillPIDsFile))

	sup := NewSupervisor("rpicam-vid", stillBin, "ffmpeg", slog.New(slog.NewTextHandler(io.Discard, nil)))
	sup.stillTimeout = 5 * time.Second

	capCtx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := sup.CaptureStill(capCtx, protocol.CameraControls{})
		errCh <- err
	}()

	pids := waitForPIDs(t, stillPIDsFile, 2, 3*time.Second)

	// IsStreaming() and ActiveCommand() must never block behind a slow CaptureStill holding opMu.
	start := time.Now()
	if sup.IsStreaming() {
		t.Fatal("expected IsStreaming() == false during CaptureStill")
	}
	if _, active := sup.ActiveCommand(); active {
		t.Fatal("expected ActiveCommand() == false during CaptureStill")
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("state read stalled for %v during CaptureStill", elapsed)
	}

	cancel()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected cancelled CaptureStill to return error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("CaptureStill did not return after context cancellation")
	}
	assertPIDsDead(t, pids, 2*time.Second)
}

func TestConcurrentStartStreamSerializesWithoutLeaks(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	vidPIDsFile := filepath.Join(dir, "vid-all.pids")
	ffPIDsFile := filepath.Join(dir, "ff-all.pids")

	vidBin := writeScript(t, dir, "vid-concurrent.sh", fmt.Sprintf(`
(trap '' TERM; sleep 60) &
gc=$!
printf "%%s\n%%s\n" "$$" "$gc" >> %q
sleep 60
`, vidPIDsFile))

	ffBin := writeScript(t, dir, "ff-concurrent.sh", fmt.Sprintf(`
(trap '' TERM; sleep 60) &
gc=$!
printf "%%s\n%%s\n" "$$" "$gc" >> %q
sleep 60
`, ffPIDsFile))

	sup := NewSupervisor(vidBin, "rpicam-still", ffBin, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sup.gracePeriod = 80 * time.Millisecond

	ctx := context.Background()
	presets := []string{"1080p15", "720p24", "480p15", "1080p15"}
	var wg sync.WaitGroup
	for _, preset := range presets {
		wg.Add(1)
		go func(p string) {
			defer wg.Done()
			if err := sup.StartStream(ctx, validStreamCmd(p), nil); err != nil {
				t.Errorf("StartStream(%s) error: %v", p, err)
			}
		}(preset)
	}
	wg.Wait()

	// Allow final pipeline to start, then stop and verify every single spawned child/grandchild is dead.
	time.Sleep(150 * time.Millisecond)
	if !sup.IsStreaming() {
		t.Fatal("expected final stream to remain active before StopStream")
	}
	sup.StopStream()

	if raw, err := os.ReadFile(vidPIDsFile); err == nil {
		var pids []int
		for _, tok := range strings.Fields(string(raw)) {
			if pid, err := strconv.Atoi(tok); err == nil && pid > 0 {
				pids = append(pids, pid)
			}
		}
		assertPIDsDead(t, pids, 2*time.Second)
	}
	if raw, err := os.ReadFile(ffPIDsFile); err == nil {
		var pids []int
		for _, tok := range strings.Fields(string(raw)) {
			if pid, err := strconv.Atoi(tok); err == nil && pid > 0 {
				pids = append(pids, pid)
			}
		}
		assertPIDsDead(t, pids, 2*time.Second)
	}
}

func TestStderrBoundedAndSRTSecretsRedacted(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	// Emit > 32 KB of junk followed by SRT secret markers in stderr, then exit non-zero.
	vidBin := writeScript(t, dir, "vid-spam.sh", `
i=0
while [ $i -lt 300 ]; do
  printf "VIDLINE-%04d-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n" "$i" >&2
  i=$((i + 1))
done
sleep 5
`)
	ffBin := writeScript(t, dir, "ff-secret-fail.sh", `
i=0
while [ $i -lt 300 ]; do
  printf "FFLINE-%04d-BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB\n" "$i" >&2
  i=$((i + 1))
done
printf "failed connecting to srt://127.0.0.1:8890?mode=caller&passphrase=my-raw-pass-999&streamid=%%23%%21%%3A%%3Am%%3Dpublish%%2Cr%%3Dcam%%2Cu%%3Dedge%%2Cs%%3Dmy-pub-tok-888\n" >&2
printf "extra leak ,s=inline-secret-777 raw=my-raw-pass-999 tok=my-pub-tok-888\n" >&2
exit 1
`)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	sup := NewSupervisor(vidBin, "rpicam-still", ffBin, logger)
	sup.gracePeriod = 100 * time.Millisecond

	errDetailCh := make(chan string, 1)
	cmd := validStreamCmd("1080p15")
	cmd.SRTPassphrase = "my-raw-pass-999"
	cmd.PublishToken = "my-pub-tok-888"

	if err := sup.StartStream(context.Background(), cmd, func(st protocol.StreamStatus, detail string) {
		if st == protocol.StreamStatusError {
			select {
			case errDetailCh <- detail:
			default:
			}
		}
	}); err != nil {
		t.Fatalf("StartStream failed: %v", err)
	}

	var detail string
	select {
	case detail = <-errDetailCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for StreamStatusError")
	}
	sup.StopStream()

	// Both vidErr and ffErr are capped at 8 KB, so combined detail must stay tightly bounded.
	if len(detail) > 2*maxStderrBytes+256 {
		t.Fatalf("error detail length %d exceeds bounded cap", len(detail))
	}

	for _, leaked := range []string{"my-raw-pass-999", "my-pub-tok-888", "inline-secret-777"} {
		if strings.Contains(detail, leaked) {
			t.Fatalf("secret %q leaked in onState detail: %s", leaked, detail)
		}
		if strings.Contains(logBuf.String(), leaked) {
			t.Fatalf("secret %q leaked in logs: %s", leaked, logBuf.String())
		}
	}
	if !strings.Contains(detail, "passphrase=[REDACTED]") {
		t.Fatalf("expected passphrase=[REDACTED] in detail, got: %s", detail)
	}
	if !strings.Contains(detail, "streamid=[REDACTED]") {
		t.Fatalf("expected streamid=[REDACTED] in detail, got: %s", detail)
	}
	if !strings.Contains(detail, ",s=[REDACTED]") {
		t.Fatalf("expected ,s=[REDACTED] in detail, got: %s", detail)
	}
}

func TestTailBufferKeepsNewestBytesWithinCap(t *testing.T) {
	t.Parallel()

	buf := newTailBuffer(16)
	_, _ = buf.Write([]byte("0123456789"))
	_, _ = buf.Write([]byte("abcdefghij"))
	if got := buf.String(); got != "456789abcdefghij" {
		t.Fatalf("tailBuffer = %q, want %q", got, "456789abcdefghij")
	}
	_, _ = buf.Write([]byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"))
	if got := buf.String(); got != "KLMNOPQRSTUVWXYZ" || len(got) != 16 {
		t.Fatalf("tailBuffer after large write = %q (len=%d)", got, len(got))
	}
}

func TestCheckDependenciesReportsPresentAndMissing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	thermalFile := filepath.Join(dir, "temp")
	if err := os.WriteFile(thermalFile, []byte("45000\n"), 0o600); err != nil {
		t.Fatalf("write fake thermal file: %v", err)
	}

	fakePaths := map[string]string{
		"rpicam-vid": "/usr/bin/rpicam-vid",
		"ffmpeg":     "/usr/bin/ffmpeg",
		"vcgencmd":   "/usr/bin/vcgencmd",
	}
	lookPath := func(name string) (string, error) {
		if p, ok := fakePaths[name]; ok {
			return p, nil
		}
		return "", errors.New("not found")
	}

	report := checkDependencies("rpicam-vid", "rpicam-still", "ffmpeg", lookPath, os.Stat, thermalFile)
	if report.AllRequiredFound() {
		t.Fatal("expected AllRequiredFound() == false when rpicam-still is missing")
	}

	byName := make(map[string]DependencyStatus, len(report.Items))
	for _, item := range report.Items {
		byName[item.Name] = item
	}

	for _, expectedFound := range []string{"rpicam-vid", "ffmpeg", "vcgencmd", "thermal_zone0"} {
		item, ok := byName[expectedFound]
		if !ok || !item.Found {
			t.Fatalf("expected %s to be found, got %+v", expectedFound, item)
		}
	}
	for _, expectedMissing := range []string{"rpicam-still", "iwgetid"} {
		item, ok := byName[expectedMissing]
		if !ok || item.Found {
			t.Fatalf("expected %s to be missing, got %+v", expectedMissing, item)
		}
	}

	var logBuf bytes.Buffer
	report.Log(slog.New(slog.NewTextHandler(&logBuf, nil)))
	logged := logBuf.String()
	if !strings.Contains(logged, "level=INFO") || !strings.Contains(logged, "/usr/bin/rpicam-vid") {
		t.Fatalf("expected Info log with resolved path, got: %s", logged)
	}
	if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "rpicam-still") {
		t.Fatalf("expected Warn log for missing rpicam-still, got: %s", logged)
	}

	summary := report.Summary()
	if !strings.Contains(summary, "[ok]") || !strings.Contains(summary, "[missing]") {
		t.Fatalf("unexpected summary output:\n%s", summary)
	}

	// Verify AllRequiredFound() == true when all required binaries are present.
	fakePaths["rpicam-still"] = "/usr/bin/rpicam-still"
	reportAll := checkDependencies("rpicam-vid", "rpicam-still", "ffmpeg", lookPath, os.Stat, filepath.Join(dir, "missing-temp"))
	if !reportAll.AllRequiredFound() {
		t.Fatalf("expected AllRequiredFound() == true, got items=%+v", reportAll.Items)
	}
	if reportAll.Items[len(reportAll.Items)-1].Found {
		t.Fatal("expected missing thermal_zone0 to report Found=false")
	}
}
