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
	"sync/atomic"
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
	// Serialize file creation against concurrent fork/exec in parallel tests to avoid Linux ETXTBSY (Go #22315).
	syscall.ForkLock.Lock()
	err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755)
	syscall.ForkLock.Unlock()
	if err != nil {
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
	sup.liveConfirmDelay = 80 * time.Millisecond

	liveCh := make(chan struct{}, 1)
	idleCh := make(chan struct{}, 1)
	errCh := make(chan string, 1)
	onState := func(st protocol.StreamStatus, detail string) {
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
		case protocol.StreamStatusError:
			select {
			case errCh <- detail:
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
	case detail := <-errCh:
		t.Fatalf("unexpected StreamStatusError while waiting for Live: %s", detail)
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

func TestEarlyExitingPipelineEmitsStartingErrorWithZeroLiveAndClearsStateBeforeCallback(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		vidScript string
		ffScript  string
	}{
		{
			name:      "rpicam-vid exits early",
			vidScript: `echo "camera busy" >&2; exit 1`,
			ffScript:  `sleep 30`,
		},
		{
			name:      "ffmpeg exits early",
			vidScript: `sleep 30`,
			ffScript:  `echo "srt auth rejected" >&2; exit 1`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			vidBin := writeScript(t, dir, "vid.sh", tc.vidScript)
			ffBin := writeScript(t, dir, "ff.sh", tc.ffScript)

			sup := NewSupervisor(vidBin, "rpicam-still", ffBin, slog.New(slog.NewTextHandler(io.Discard, nil)))
			sup.gracePeriod = 80 * time.Millisecond
			sup.liveConfirmDelay = 300 * time.Millisecond

			type stateObs struct {
				status    protocol.StreamStatus
				streaming bool
			}
			var mu sync.Mutex
			var observed []stateObs
			termCh := make(chan protocol.StreamStatus, 1)

			err := sup.StartStream(context.Background(), validStreamCmd("1080p15"), func(st protocol.StreamStatus, _ string) {
				mu.Lock()
				observed = append(observed, stateObs{status: st, streaming: sup.IsStreaming()})
				mu.Unlock()
				if st == protocol.StreamStatusError || st == protocol.StreamStatusIdle {
					select {
					case termCh <- st:
					default:
					}
				}
			})
			if err != nil {
				t.Fatalf("StartStream failed: %v", err)
			}

			select {
			case got := <-termCh:
				if got != protocol.StreamStatusError {
					t.Fatalf("terminal status = %q, want %q", got, protocol.StreamStatusError)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for terminal error state")
			}
			sup.StopStream()

			mu.Lock()
			defer mu.Unlock()
			if len(observed) != 2 {
				t.Fatalf("expected exactly [Starting, Error], got %+v", observed)
			}
			if observed[0].status != protocol.StreamStatusStarting {
				t.Fatalf("first state = %q, want starting", observed[0].status)
			}
			if observed[1].status != protocol.StreamStatusError {
				t.Fatalf("second state = %q, want error", observed[1].status)
			}
			if observed[1].streaming {
				t.Fatal("expected sup.IsStreaming() == false inside terminal Error callback")
			}
		})
	}
}

func TestTerminalIdleCallbackSeesIsStreamingFalseAndStartingOutsideOpMu(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	vidBin := writeScript(t, dir, "vid.sh", `sleep 30`)
	ffBin := writeScript(t, dir, "ff.sh", `sleep 30`)

	sup := NewSupervisor(vidBin, "rpicam-still", ffBin, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sup.gracePeriod = 80 * time.Millisecond
	sup.liveConfirmDelay = 80 * time.Millisecond

	startingEntered := make(chan struct{}, 1)
	releaseStarting := make(chan struct{})
	liveCh := make(chan struct{}, 1)
	var idleSawStreaming bool
	var mu sync.Mutex

	startDone := make(chan error, 1)
	go func() {
		startDone <- sup.StartStream(context.Background(), validStreamCmd("1080p15"), func(st protocol.StreamStatus, _ string) {
			switch st {
			case protocol.StreamStatusStarting:
				select {
				case startingEntered <- struct{}{}:
				default:
				}
				<-releaseStarting
			case protocol.StreamStatusLive:
				select {
				case liveCh <- struct{}{}:
				default:
				}
			case protocol.StreamStatusIdle:
				mu.Lock()
				idleSawStreaming = sup.IsStreaming()
				mu.Unlock()
			}
		})
	}()

	// StartStream must return without waiting for slow onState(Starting) callback (runs outside opMu).
	select {
	case err := <-startDone:
		if err != nil {
			t.Fatalf("StartStream failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(releaseStarting)
		t.Fatal("StartStream blocked behind slow onState(Starting) callback")
	}

	select {
	case <-startingEntered:
	case <-time.After(2 * time.Second):
		close(releaseStarting)
		t.Fatal("timed out waiting for StreamStatusStarting callback")
	}
	close(releaseStarting)

	select {
	case <-liveCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StreamStatusLive")
	}

	sup.StopStream()
	mu.Lock()
	defer mu.Unlock()
	if idleSawStreaming {
		t.Fatal("expected sup.IsStreaming() == false inside terminal Idle callback")
	}
}

func TestBuildSRTURLAndStartStreamValidation(t *testing.T) {
	t.Parallel()

	badAddrs := []string{
		"",
		"cam.example.com",
		" cam.example.com:8890",
		"cam.example.com:0",
		"cam.example.com:70000",
		":8890",
		"cam.example.com?foo=bar:8890",
	}
	for _, addr := range badAddrs {
		cmd := validStreamCmd("1080p15")
		cmd.SRTAddress = addr
		if _, err := BuildSRTURL(cmd); err == nil {
			t.Fatalf("BuildSRTURL accepted invalid srt_address %q", addr)
		}
	}

	// IPv6 host:port must round-trip cleanly.
	ipv6Cmd := validStreamCmd("1080p15")
	ipv6Cmd.SRTAddress = "[::1]:8890"
	gotURL, err := BuildSRTURL(ipv6Cmd)
	if err != nil {
		t.Fatalf("BuildSRTURL failed for IPv6 address: %v", err)
	}
	if !strings.HasPrefix(gotURL, "srt://[::1]:8890?") {
		t.Fatalf("unexpected IPv6 srt URL: %s", gotURL)
	}

	// StartStream must invoke cmd.Validate() before acquiring opMu or spawning processes.
	sup := NewSupervisor("rpicam-vid", "rpicam-still", "ffmpeg", slog.New(slog.NewTextHandler(io.Discard, nil)))
	badPassCmd := validStreamCmd("1080p15")
	badPassCmd.SRTPassphrase = "short" // < 10 chars rejected by cmd.Validate()
	if err := sup.StartStream(context.Background(), badPassCmd, nil); err == nil {
		t.Fatal("expected StartStream to reject short SRT passphrase via cmd.Validate()")
	}
}

func TestConcurrentSlowCaptureStillAndStartStreamZeroCSIOverlap(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	csiLockDir := filepath.Join(dir, "csi.lock")
	stillEnteredFile := filepath.Join(dir, "still.entered")
	overlapFile := filepath.Join(dir, "overlap.flag")
	vidEnteredFile := filepath.Join(dir, "vid.entered")

	// Both fake rpicam-still and fake rpicam-vid acquire an atomic mkdir lock representing
	// exclusive CSI hardware ownership. Any concurrent overlap writes overlap.flag and exits non-zero.
	stillBin := writeScript(t, dir, "still-csi.sh", fmt.Sprintf(`
if ! mkdir %q 2>/dev/null; then
  echo "STILL_OVERLAP" > %q
  exit 2
fi
touch %q
sleep 0.25
rmdir %q
printf "FAKEJPEG"
`, csiLockDir, overlapFile, stillEnteredFile, csiLockDir))

	vidBin := writeScript(t, dir, "vid-csi.sh", fmt.Sprintf(`
if ! mkdir %q 2>/dev/null; then
  echo "VID_OVERLAP" > %q
  exit 2
fi
touch %q
trap 'rmdir %q 2>/dev/null; exit 0' TERM INT
sleep 30
`, csiLockDir, overlapFile, vidEnteredFile, csiLockDir))

	ffBin := writeScript(t, dir, "ff-csi.sh", `sleep 30`)

	sup := NewSupervisor(vidBin, stillBin, ffBin, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sup.gracePeriod = 100 * time.Millisecond
	sup.liveConfirmDelay = 80 * time.Millisecond

	stillDone := make(chan error, 1)
	go func() {
		img, err := sup.CaptureStill(context.Background(), protocol.CameraControls{})
		if err == nil && string(img) != "FAKEJPEG" {
			err = fmt.Errorf("unexpected still payload %q", string(img))
		}
		stillDone <- err
	}()

	// Wait until rpicam-still actually owns the CSI device, then invoke StartStream concurrently.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(stillEnteredFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(stillEnteredFile); err != nil {
		t.Fatal("timed out waiting for CaptureStill to acquire CSI")
	}

	liveCh := make(chan struct{}, 1)
	startErr := sup.StartStream(context.Background(), validStreamCmd("1080p15"), func(st protocol.StreamStatus, _ string) {
		if st == protocol.StreamStatusLive {
			select {
			case liveCh <- struct{}{}:
			default:
			}
		}
	})
	if startErr != nil {
		t.Fatalf("StartStream failed: %v", startErr)
	}

	select {
	case err := <-stillDone:
		if err != nil {
			t.Fatalf("CaptureStill failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for CaptureStill to complete")
	}

	select {
	case <-liveCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for StreamStatusLive after CaptureStill")
	}

	sup.StopStream()

	if raw, err := os.ReadFile(overlapFile); err == nil {
		t.Fatalf("CSI overlap detected (Invariant #1 violated): %s", string(raw))
	}
	if _, err := os.Stat(vidEnteredFile); err != nil {
		t.Fatal("expected fake rpicam-vid to have acquired CSI after CaptureStill finished")
	}
}

func TestSupervisorCheckLivenessDetectsWedgedOpMuWithoutBlocking(t *testing.T) {
	t.Parallel()

	sup := NewSupervisor("rpicam-vid", "rpicam-still", "ffmpeg", slog.New(slog.NewTextHandler(io.Discard, nil)))
	sup.stillTimeout = 10 * time.Second

	var mu sync.Mutex
	now := time.Date(2026, time.December, 20, 5, 0, 0, 0, time.UTC)
	sup.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	if err := sup.CheckLiveness(); err != nil {
		t.Fatalf("expected healthy when opMu free, got %v", err)
	}

	// Simulate an in-flight CSI operation holding opMu.
	sup.lockOp()
	defer sup.unlockOp()

	// Within stillTimeout + 5s (15s) -> still healthy.
	mu.Lock()
	now = now.Add(14 * time.Second)
	mu.Unlock()
	if err := sup.CheckLiveness(); err != nil {
		t.Fatalf("expected healthy while opMu held 14s <= 15s, got %v", err)
	}

	// Beyond stillTimeout + 5s -> CheckLiveness must report error immediately without blocking on opMu.
	mu.Lock()
	now = now.Add(2 * time.Second)
	mu.Unlock()
	start := time.Now()
	err := sup.CheckLiveness()
	if err == nil {
		t.Fatal("expected CheckLiveness error when opMu held past stillTimeout+5s")
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatalf("CheckLiveness blocked for %v while opMu was held", time.Since(start))
	}
}

func TestSupervisorLiveReplacementSuppressesStaleIdleAndPreservesSingleCSI(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	csiLockDir := filepath.Join(dir, "csi.lock")
	overlapFile := filepath.Join(dir, "overlap.flag")

	vidBin := writeScript(t, dir, "vid-replace.sh", fmt.Sprintf(`
if ! mkdir %q 2>/dev/null; then
  echo "VID_OVERLAP" > %q
  exit 2
fi
trap 'rmdir %q 2>/dev/null; exit 0' TERM INT
sleep 30
`, csiLockDir, overlapFile, csiLockDir))

	ffBin := writeScript(t, dir, "ff-replace.sh", `sleep 30`)

	sup := NewSupervisor(vidBin, "rpicam-still", ffBin, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sup.gracePeriod = 100 * time.Millisecond
	sup.liveConfirmDelay = 60 * time.Millisecond

	type event struct {
		status protocol.StreamStatus
		detail string
	}
	var evMu sync.Mutex
	var events []event
	evCh := make(chan event, 16)
	onState := func(st protocol.StreamStatus, detail string) {
		ev := event{status: st, detail: detail}
		evMu.Lock()
		events = append(events, ev)
		evMu.Unlock()
		evCh <- ev
	}

	waitStatus := func(want protocol.StreamStatus) {
		t.Helper()
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		for {
			select {
			case ev := <-evCh:
				if ev.status == want {
					return
				}
			case <-timer.C:
				t.Fatalf("timed out waiting for status %q (seen=%+v)", want, events)
			}
		}
	}

	ctx := context.Background()
	if err := sup.StartStream(ctx, validStreamCmd("1080p15"), onState); err != nil {
		t.Fatalf("first StartStream failed: %v", err)
	}
	waitStatus(protocol.StreamStatusLive)

	// Replacing the active stream must NOT emit a spurious Idle("") for the outgoing pipeline.
	if err := sup.StartStream(ctx, validStreamCmd("720p24"), onState); err != nil {
		t.Fatalf("replacement StartStream failed: %v", err)
	}
	waitStatus(protocol.StreamStatusLive)

	// External StopStream must still emit Idle("").
	sup.StopStream()
	waitStatus(protocol.StreamStatusIdle)

	if raw, err := os.ReadFile(overlapFile); err == nil {
		t.Fatalf("CSI overlap detected during live replacement: %s", string(raw))
	}

	evMu.Lock()
	defer evMu.Unlock()
	want := []event{
		{status: protocol.StreamStatusStarting, detail: ""},
		{status: protocol.StreamStatusLive, detail: ""},
		{status: protocol.StreamStatusStarting, detail: ""},
		{status: protocol.StreamStatusLive, detail: ""},
		{status: protocol.StreamStatusIdle, detail: ""},
	}
	if !slices.Equal(events, want) {
		t.Fatalf("stream state sequence = %+v, want %+v", events, want)
	}
}

func TestSupervisorCheckLivenessPreservesMonotonicClockAndUnlockClears(t *testing.T) {
	t.Parallel()

	sup := NewSupervisor("rpicam-vid", "rpicam-still", "ffmpeg", slog.New(slog.NewTextHandler(io.Discard, nil)))
	sup.stillTimeout = 10 * time.Second

	// Default time.Now() preserves Go's monotonic clock reading in opHoldStart.
	sup.lockOp()
	stored := sup.opHoldStart.Load()
	if stored == nil {
		sup.unlockOp()
		t.Fatal("expected opHoldStart to be non-nil while opMu held")
	}
	if !strings.Contains(stored.String(), " m=") {
		sup.unlockOp()
		t.Fatalf("expected opHoldStart to preserve Go monotonic reading, got %q", stored.String())
	}

	// Concurrent lock-free CheckLiveness calls while opMu is held must never block or race.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				if err := sup.CheckLiveness(); err != nil {
					t.Errorf("unexpected liveness error on fresh lock: %v", err)
				}
			}
		}()
	}
	wg.Wait()

	sup.unlockOp()
	if got := sup.opHoldStart.Load(); got != nil {
		t.Fatalf("expected opHoldStart to be nil after unlockOp, got %v", *got)
	}

	// Verify monotonic-preserving synthetic progression and backward wall-clock step safety.
	base := time.Now()
	var clockMu sync.Mutex
	cur := base
	sup.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	}

	sup.lockOp()
	defer sup.unlockOp()

	// Simulated backward clock step yields negative elapsed duration -> stays healthy.
	clockMu.Lock()
	cur = base.Add(-10 * time.Minute)
	clockMu.Unlock()
	if err := sup.CheckLiveness(); err != nil {
		t.Fatalf("expected healthy on backward clock delta, got %v", err)
	}

	// Forward monotonic advance past stillTimeout + 5s -> reports error.
	clockMu.Lock()
	cur = base.Add(16 * time.Second)
	clockMu.Unlock()
	if err := sup.CheckLiveness(); err == nil {
		t.Fatal("expected CheckLiveness error when monotonic duration exceeds stillTimeout + 5s")
	}
}

func TestStartAndStopStreamWaitForBlockingTerminalCallbackInOrder(t *testing.T) {
	t.Parallel()

	t.Run("StartStream waits for outgoing terminal Error callback", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		// First invocation fails quickly to trigger terminal Error; second stays alive.
		countFile := filepath.Join(dir, "ff.count")
		vidBin := writeScript(t, dir, "vid.sh", `sleep 30`)
		ffBin := writeScript(t, dir, "ff.sh", fmt.Sprintf(`
if [ ! -f %q ]; then
  touch %q
  echo "simulated srt reject" >&2
  exit 1
fi
sleep 30
`, countFile, countFile))

		sup := NewSupervisor(vidBin, "rpicam-still", ffBin, slog.New(slog.NewTextHandler(io.Discard, nil)))
		sup.gracePeriod = 60 * time.Millisecond
		sup.liveConfirmDelay = 80 * time.Millisecond

		var evMu sync.Mutex
		var events []string
		record := func(ev string) {
			evMu.Lock()
			events = append(events, ev)
			evMu.Unlock()
		}

		errEntered := make(chan struct{})
		releaseErr := make(chan struct{})
		var sawStreamingInErr, sawActiveCmdInErr atomic.Bool

		onState1 := func(st protocol.StreamStatus, _ string) {
			switch st {
			case protocol.StreamStatusStarting:
				record("p1:starting")
			case protocol.StreamStatusError:
				sawStreamingInErr.Store(sup.IsStreaming())
				_, active := sup.ActiveCommand()
				sawActiveCmdInErr.Store(active)
				record("p1:error:enter")
				close(errEntered)
				<-releaseErr
				record("p1:error:exit")
			default:
				record("p1:" + string(st))
			}
		}

		ctx := context.Background()
		if err := sup.StartStream(ctx, validStreamCmd("1080p15"), onState1); err != nil {
			t.Fatalf("first StartStream failed: %v", err)
		}

		select {
		case <-errEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for p1 terminal Error callback")
		}

		if sawStreamingInErr.Load() {
			close(releaseErr)
			t.Fatal("expected IsStreaming() == false inside terminal Error callback")
		}
		if sawActiveCmdInErr.Load() {
			close(releaseErr)
			t.Fatal("expected ActiveCommand() == false inside terminal Error callback")
		}

		p2Live := make(chan struct{}, 1)
		start2Done := make(chan error, 1)
		go func() {
			start2Done <- sup.StartStream(ctx, validStreamCmd("720p24"), func(st protocol.StreamStatus, _ string) {
				record("p2:" + string(st))
				if st == protocol.StreamStatusLive {
					select {
					case p2Live <- struct{}{}:
					default:
					}
				}
			})
		}()

		// StartStream MUST block while p1's terminal Error callback is still executing.
		select {
		case err := <-start2Done:
			close(releaseErr)
			t.Fatalf("StartStream returned prematurely (err=%v) while outgoing terminal callback was blocked", err)
		case <-time.After(100 * time.Millisecond):
		}

		evMu.Lock()
		for _, ev := range events {
			if strings.HasPrefix(ev, "p2:") {
				evMu.Unlock()
				close(releaseErr)
				t.Fatalf("p2 emitted %q before p1 terminal callback finished (events=%v)", ev, events)
			}
		}
		evMu.Unlock()

		close(releaseErr)

		select {
		case err := <-start2Done:
			if err != nil {
				t.Fatalf("second StartStream failed: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("second StartStream did not return after terminal callback unblocked")
		}

		select {
		case <-p2Live:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for p2 StreamStatusLive")
		}

		sup.StopStream()

		evMu.Lock()
		defer evMu.Unlock()
		want := []string{
			"p1:starting",
			"p1:error:enter",
			"p1:error:exit",
			"p2:starting",
			"p2:live",
			"p2:idle",
		}
		if !slices.Equal(events, want) {
			t.Fatalf("event sequence = %v, want %v", events, want)
		}
	})

	t.Run("StopStream waits for outgoing terminal Idle callback", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		vidBin := writeScript(t, dir, "vid.sh", `sleep 30`)
		ffBin := writeScript(t, dir, "ff.sh", `sleep 30`)

		sup := NewSupervisor(vidBin, "rpicam-still", ffBin, slog.New(slog.NewTextHandler(io.Discard, nil)))
		sup.gracePeriod = 60 * time.Millisecond
		sup.liveConfirmDelay = 60 * time.Millisecond

		liveCh := make(chan struct{}, 1)
		idleEntered := make(chan struct{})
		releaseIdle := make(chan struct{})
		var idleFinished, sawStreamingInIdle, sawActiveCmdInIdle atomic.Bool

		onState := func(st protocol.StreamStatus, _ string) {
			switch st {
			case protocol.StreamStatusLive:
				select {
				case liveCh <- struct{}{}:
				default:
				}
			case protocol.StreamStatusIdle:
				sawStreamingInIdle.Store(sup.IsStreaming())
				_, active := sup.ActiveCommand()
				sawActiveCmdInIdle.Store(active)
				close(idleEntered)
				<-releaseIdle
				idleFinished.Store(true)
			}
		}

		if err := sup.StartStream(context.Background(), validStreamCmd("1080p15"), onState); err != nil {
			t.Fatalf("StartStream failed: %v", err)
		}

		select {
		case <-liveCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for StreamStatusLive")
		}

		stopDone := make(chan struct{})
		go func() {
			defer close(stopDone)
			sup.StopStream()
		}()

		select {
		case <-idleEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for terminal Idle callback")
		}

		if sawStreamingInIdle.Load() {
			close(releaseIdle)
			t.Fatal("expected IsStreaming() == false inside terminal Idle callback")
		}
		if sawActiveCmdInIdle.Load() {
			close(releaseIdle)
			t.Fatal("expected ActiveCommand() == false inside terminal Idle callback")
		}

		select {
		case <-stopDone:
			close(releaseIdle)
			t.Fatal("StopStream returned before terminal Idle callback completed")
		case <-time.After(100 * time.Millisecond):
		}

		close(releaseIdle)

		select {
		case <-stopDone:
		case <-time.After(3 * time.Second):
			t.Fatal("StopStream did not return after terminal Idle callback unblocked")
		}

		if !idleFinished.Load() {
			t.Fatal("expected terminal Idle callback to have finished before StopStream returned")
		}
	})
}

func TestSupervisorCheckLivenessDetectsWedgedTeardownWithoutBlocking(t *testing.T) {
	t.Parallel()

	sup := NewSupervisor("rpicam-vid", "rpicam-still", "ffmpeg", slog.New(slog.NewTextHandler(io.Discard, nil)))
	sup.gracePeriod = 400 * time.Millisecond

	var clockMu sync.Mutex
	cur := time.Date(2026, time.December, 20, 6, 0, 0, 0, time.UTC)
	sup.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	}

	budget := sup.graceDuration() + defaultWaitDelay + livenessOpMuSlack

	// Healthy when no teardown is in progress.
	if err := sup.CheckLiveness(); err != nil {
		t.Fatalf("expected healthy with nil teardownStart, got %v", err)
	}

	// Verify terminatePipelineProcs records and clears teardownStart cleanly.
	sup.terminatePipelineProcs()
	if got := sup.teardownStart.Load(); got != nil {
		t.Fatalf("expected teardownStart cleared after terminatePipelineProcs, got %v", *got)
	}

	// Simulate an active pipeline teardown (e.g. spontaneous crash) while opMu is held separately.
	teardownStarted := cur
	sup.teardownStart.Store(&teardownStarted)
	defer sup.teardownStart.Store(nil)

	// Hold raw opMu without opHoldStart to confirm CheckLiveness never blocks on opMu.
	sup.opMu.Lock()
	defer sup.opMu.Unlock()

	// Within budget (and at exact boundary) -> stays healthy.
	clockMu.Lock()
	cur = teardownStarted.Add(budget)
	clockMu.Unlock()
	if err := sup.CheckLiveness(); err != nil {
		t.Fatalf("expected healthy at exact teardown budget (%s), got %v", budget, err)
	}

	// Concurrent lock-free checks while teardown is within budget must not race or block.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				if err := sup.CheckLiveness(); err != nil {
					t.Errorf("unexpected error within teardown budget: %v", err)
				}
			}
		}()
	}
	wg.Wait()

	// Exceeding teardown budget -> fails immediately without blocking on opMu.
	clockMu.Lock()
	cur = teardownStarted.Add(budget + 100*time.Millisecond)
	clockMu.Unlock()

	start := time.Now()
	err := sup.CheckLiveness()
	if err == nil {
		t.Fatalf("expected CheckLiveness error once teardown exceeded budget %s", budget)
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatalf("CheckLiveness blocked for %v while opMu was held", time.Since(start))
	}

	// Clearing teardownStart restores health.
	sup.teardownStart.Store(nil)
	if err := sup.CheckLiveness(); err != nil {
		t.Fatalf("expected healthy after teardownStart cleared, got %v", err)
	}
}
