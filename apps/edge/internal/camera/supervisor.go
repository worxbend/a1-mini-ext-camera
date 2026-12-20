package camera

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

const (
	maxStderrBytes          = 8 * 1024
	defaultGracePeriod      = 300 * time.Millisecond
	defaultStillTimeout     = 10 * time.Second
	defaultWaitDelay        = 2 * time.Second
	defaultLiveConfirmDelay = 1200 * time.Millisecond
	livenessOpMuSlack       = 5 * time.Second
)

// ErrBusyStreaming is returned by CaptureStill when rpicam-vid currently holds the CSI camera.
var ErrBusyStreaming = errors.New("busy_streaming: CSI camera held by live stream")

var (
	rePassphrase = regexp.MustCompile(`(?i)(passphrase=)([^&\s'"\]]+)`)
	reStreamID   = regexp.MustCompile(`(?i)(streamid=)([^&\s'"\]]+)`)
	reSRTSecret  = regexp.MustCompile(`(?i)((?:,|%2c)s(?:=|%3d))([^,&\s'"\]]+)`)
)

// Supervisor enforces the Single-CSI-Owner invariant on Raspberry Pi Zero 2 W:
// rpicam-still is never invoked while rpicam-vid owns the CSI device.
type Supervisor struct {
	rpicamVidBin     string
	rpicamStillBin   string
	ffmpegBin        string
	logger           *slog.Logger
	gracePeriod      time.Duration
	stillTimeout     time.Duration
	liveConfirmDelay time.Duration
	now              func() time.Time

	// opMu serializes CSI hardware operations (StartStream, StopStream, CaptureStill)
	// so rpicam-vid and rpicam-still never overlap.
	opMu          sync.Mutex
	opHoldStart   atomic.Pointer[time.Time]
	teardownStart atomic.Pointer[time.Time]

	// mu protects short-lived state reads/writes only so IsStreaming/ActiveCommand never stall.
	mu           sync.Mutex
	streaming    bool
	activeCmd    *protocol.StartStreamCommand
	cancelStream context.CancelFunc
	streamDone   chan struct{}
	suppressIdle *atomic.Bool
}

// NewSupervisor creates a CSI camera pipeline supervisor.
func NewSupervisor(rpicamVidBin, rpicamStillBin, ffmpegBin string, logger *slog.Logger) *Supervisor {
	if rpicamVidBin == "" {
		rpicamVidBin = "rpicam-vid"
	}
	if rpicamStillBin == "" {
		rpicamStillBin = "rpicam-still"
	}
	if ffmpegBin == "" {
		ffmpegBin = "ffmpeg"
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Supervisor{
		rpicamVidBin:     rpicamVidBin,
		rpicamStillBin:   rpicamStillBin,
		ffmpegBin:        ffmpegBin,
		logger:           logger,
		gracePeriod:      defaultGracePeriod,
		stillTimeout:     defaultStillTimeout,
		liveConfirmDelay: defaultLiveConfirmDelay,
		now:              time.Now,
	}
}

// BuildRpicamVidArgs returns validated arguments for hardware H.264 capture on Pi Zero 2 W.
// Rotation is restricted to HardwareRotationDeg() (0 or 180) so libcamera never errors on transpose.
func BuildRpicamVidArgs(profile protocol.StreamProfile, controls protocol.CameraControls) []string {
	intra := max(profile.FPS*profile.KeyframeSec, 1)
	args := []string{
		"--nopreview",
		"-t", "0",
		"--codec", "h264",
		"--inline",
		"--flush",
		"--width", strconv.Itoa(profile.Width),
		"--height", strconv.Itoa(profile.Height),
		"--framerate", strconv.Itoa(profile.FPS),
		"--bitrate", strconv.Itoa(profile.BitrateKbps * 1000),
		"--intra", strconv.Itoa(intra),
		"--rotation", strconv.Itoa(controls.HardwareRotationDeg()),
	}
	if controls.HFlip {
		args = append(args, "--hflip")
	}
	if controls.VFlip {
		args = append(args, "--vflip")
	}
	if controls.EV != 0 {
		args = append(args, "--ev", fmt.Sprintf("%.2f", controls.EV))
	}
	if controls.AWB != "" {
		args = append(args, "--awb", controls.AWB)
	}
	args = append(args, "-o", "-")
	return args
}

// BuildRpicamStillArgs returns arguments for a single-frame idle JPEG capture.
func BuildRpicamStillArgs(controls protocol.CameraControls) []string {
	args := []string{
		"--nopreview",
		"-t", "1",
		"--immediate",
		"--encoding", "jpg",
		"--quality", "88",
		"--rotation", strconv.Itoa(controls.HardwareRotationDeg()),
	}
	if controls.HFlip {
		args = append(args, "--hflip")
	}
	if controls.VFlip {
		args = append(args, "--vflip")
	}
	if controls.EV != 0 {
		args = append(args, "--ev", fmt.Sprintf("%.2f", controls.EV))
	}
	if controls.AWB != "" {
		args = append(args, "--awb", controls.AWB)
	}
	args = append(args, "-o", "-")
	return args
}

// BuildSRTURL constructs the encrypted SRT caller URL for MediaMTX ingest.
func BuildSRTURL(cmd protocol.StartStreamCommand) (string, error) {
	if cmd.SRTAddress == "" || cmd.SRTAddress != strings.TrimSpace(cmd.SRTAddress) {
		return "", fmt.Errorf("invalid srt_address %q (expected trimmed host:port)", cmd.SRTAddress)
	}
	host, portStr, err := net.SplitHostPort(cmd.SRTAddress)
	if err != nil || host == "" || strings.ContainsAny(host, " \t\r\n/?#@") {
		return "", fmt.Errorf("invalid srt_address %q (expected valid host:port)", cmd.SRTAddress)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 || portStr != strconv.Itoa(port) {
		return "", fmt.Errorf("invalid srt_address port %q", portStr)
	}
	streamID, err := cmd.FormatSRTStreamID()
	if err != nil {
		return "", err
	}
	q := url.Values{}
	q.Set("mode", "caller")
	q.Set("latency", "200000")
	q.Set("streamid", streamID)
	if cmd.SRTPassphrase != "" {
		q.Set("passphrase", cmd.SRTPassphrase)
	}
	return fmt.Sprintf("srt://%s?%s", net.JoinHostPort(host, portStr), q.Encode()), nil
}

// StartStream stops any running stream and starts `rpicam-vid | ffmpeg -> srt://...`.
func (s *Supervisor) StartStream(parentCtx context.Context, cmd protocol.StartStreamCommand, onState func(protocol.StreamStatus, string)) error {
	if err := cmd.Validate(); err != nil {
		return err
	}
	srtURL, err := BuildSRTURL(cmd)
	if err != nil {
		return err
	}

	s.lockOp()
	defer s.unlockOp()

	// Ensure previous CSI owner exits completely before starting a new one.
	// Suppress the outgoing pipeline's terminal Idle("") callback so a live replacement
	// never emits a stale Idle between the outgoing and incoming pipelines.
	s.stopStreamLocked(false)

	if err := parentCtx.Err(); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(parentCtx)
	done := make(chan struct{})
	suppressIdle := &atomic.Bool{}
	cmdCopy := cmd

	s.mu.Lock()
	s.streaming = true
	s.activeCmd = &cmdCopy
	s.cancelStream = cancel
	s.streamDone = done
	s.suppressIdle = suppressIdle
	s.mu.Unlock()

	go s.runPipeline(ctx, cancel, done, suppressIdle, cmdCopy, srtURL, onState)
	return nil
}

// StopStream halts the active capture pipeline and waits for CSI release.
func (s *Supervisor) StopStream() {
	s.lockOp()
	defer s.unlockOp()
	s.stopStreamLocked(true)
}

// CheckLiveness verifies that CSI hardware operations (opMu) and active pipeline
// teardowns have not stalled past their safety limits. It never blocks on opMu.
func (s *Supervisor) CheckLiveness() error {
	if start := s.opHoldStart.Load(); start != nil {
		maxHold := s.stillTimeoutDuration() + livenessOpMuSlack
		held := s.nowTime().Sub(*start)
		if held > maxHold {
			return fmt.Errorf("camera supervisor opMu held for %s (limit %s)", held.Round(time.Millisecond), maxHold)
		}
	}
	if start := s.teardownStart.Load(); start != nil {
		maxTeardown := s.graceDuration() + defaultWaitDelay + livenessOpMuSlack
		elapsed := s.nowTime().Sub(*start)
		if elapsed > maxTeardown {
			return fmt.Errorf("camera supervisor pipeline teardown stalled for %s (limit %s)", elapsed.Round(time.Millisecond), maxTeardown)
		}
	}
	return nil
}

func (s *Supervisor) lockOp() {
	s.opMu.Lock()
	now := s.nowTime()
	s.opHoldStart.Store(&now)
}

func (s *Supervisor) unlockOp() {
	s.opHoldStart.Store(nil)
	s.opMu.Unlock()
}

func (s *Supervisor) nowTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Supervisor) stillTimeoutDuration() time.Duration {
	if s.stillTimeout > 0 {
		return s.stillTimeout
	}
	return defaultStillTimeout
}

func (s *Supervisor) liveConfirmDuration() time.Duration {
	if s.liveConfirmDelay > 0 {
		return s.liveConfirmDelay
	}
	return defaultLiveConfirmDelay
}

func (s *Supervisor) markStreamStopped(done chan struct{}) {
	s.mu.Lock()
	if s.streamDone == done {
		s.streaming = false
		s.activeCmd = nil
	}
	s.mu.Unlock()
}

func (s *Supervisor) finishStream(done chan struct{}) {
	s.mu.Lock()
	if s.streamDone == done {
		s.streaming = false
		s.activeCmd = nil
		s.cancelStream = nil
		s.streamDone = nil
		s.suppressIdle = nil
	}
	s.mu.Unlock()
}

func (s *Supervisor) terminatePipelineProcs(procs ...*managedProc) {
	now := s.nowTime()
	s.teardownStart.Store(&now)
	defer s.teardownStart.Store(nil)
	terminateProcs(s.graceDuration(), procs...)
}

func (s *Supervisor) stopStreamLocked(emitIdle bool) {
	s.mu.Lock()
	cancel := s.cancelStream
	done := s.streamDone
	if !emitIdle && s.suppressIdle != nil {
		s.suppressIdle.Store(true)
	}
	s.cancelStream = nil
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// ActiveCommand returns a copy of the currently running StartStreamCommand, if streaming.
func (s *Supervisor) ActiveCommand() (protocol.StartStreamCommand, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.streaming || s.activeCmd == nil {
		return protocol.StartStreamCommand{}, false
	}
	return *s.activeCmd, true
}

// IsStreaming reports whether rpicam-vid currently holds the CSI camera.
func (s *Supervisor) IsStreaming() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streaming
}

// CaptureStill captures a single JPEG frame ONLY when the CSI camera is idle.
func (s *Supervisor) CaptureStill(ctx context.Context, controls protocol.CameraControls) ([]byte, error) {
	s.lockOp()
	defer s.unlockOp()

	if s.IsStreaming() {
		return nil, ErrBusyStreaming
	}
	if err := controls.Validate(); err != nil {
		return nil, err
	}

	capCtx, cancel := context.WithTimeout(ctx, s.stillTimeoutDuration())
	defer cancel()

	cmd := exec.CommandContext(capCtx, s.rpicamStillBin, BuildRpicamStillArgs(controls)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pid := cmd.Process.Pid
		if pid > 0 {
			err := syscall.Kill(-pid, syscall.SIGKILL)
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
			return err
		}
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = defaultWaitDelay

	var out bytes.Buffer
	errBuf := newTailBuffer(maxStderrBytes)
	cmd.Stdout = &out
	cmd.Stderr = errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("rpicam-still failed: %w (%s)", err, strings.TrimSpace(errBuf.String()))
	}
	if out.Len() == 0 {
		return nil, errors.New("rpicam-still produced empty output")
	}
	return out.Bytes(), nil
}

func (s *Supervisor) runPipeline(ctx context.Context, cancel context.CancelFunc, done chan struct{}, suppressIdle *atomic.Bool, cmd protocol.StartStreamCommand, srtURL string, onState func(protocol.StreamStatus, string)) {
	defer func() {
		cancel()
		s.finishStream(done)
		close(done)
	}()

	emitIdle := func() {
		if onState != nil && (suppressIdle == nil || !suppressIdle.Load()) {
			onState(protocol.StreamStatusIdle, "")
		}
	}

	if ctx.Err() != nil {
		s.markStreamStopped(done)
		emitIdle()
		return
	}

	if onState != nil {
		onState(protocol.StreamStatusStarting, "")
	}

	if ctx.Err() != nil {
		s.markStreamStopped(done)
		emitIdle()
		return
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		s.markStreamStopped(done)
		if onState != nil {
			onState(protocol.StreamStatusError, err.Error())
		}
		return
	}

	vid := exec.Command(s.rpicamVidBin, BuildRpicamVidArgs(cmd.Profile, cmd.Controls)...)
	vid.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	vid.WaitDelay = defaultWaitDelay
	vid.Stdout = pw

	ff := exec.Command(s.ffmpegBin,
		"-hide_banner", "-loglevel", "warning",
		"-fflags", "nobuffer",
		"-f", "h264",
		"-i", "pipe:0",
		"-c:v", "copy",
		"-f", "mpegts",
		srtURL,
	)
	ff.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	ff.WaitDelay = defaultWaitDelay
	ff.Stdin = pr

	vidErr := newTailBuffer(maxStderrBytes)
	ffErr := newTailBuffer(maxStderrBytes)
	vid.Stderr = vidErr
	ff.Stderr = ffErr

	if ctx.Err() != nil {
		_ = pr.Close()
		_ = pw.Close()
		s.markStreamStopped(done)
		emitIdle()
		return
	}

	ffProc, err := startManagedProc(ff)
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		detail := redactSRTSecrets(fmt.Sprintf("start ffmpeg: %v", err), cmd)
		s.logger.Warn("stream pipeline failed to start ffmpeg", "detail", detail)
		s.markStreamStopped(done)
		if onState != nil {
			onState(protocol.StreamStatusError, detail)
		}
		return
	}
	_ = pr.Close()

	if ctx.Err() != nil {
		_ = pw.Close()
		s.terminatePipelineProcs(ffProc)
		s.markStreamStopped(done)
		emitIdle()
		return
	}

	vidProc, err := startManagedProc(vid)
	if err != nil {
		_ = pw.Close()
		s.terminatePipelineProcs(ffProc)
		detail := redactSRTSecrets(fmt.Sprintf("start rpicam-vid: %v", err), cmd)
		s.logger.Warn("stream pipeline failed to start rpicam-vid", "detail", detail)
		s.markStreamStopped(done)
		if onState != nil {
			onState(protocol.StreamStatusError, detail)
		}
		return
	}
	_ = pw.Close()

	var teardownOnce sync.Once
	teardown := func() {
		teardownOnce.Do(func() {
			s.terminatePipelineProcs(vidProc, ffProc)
		})
	}
	defer teardown()

	if ctx.Err() != nil {
		teardown()
		s.markStreamStopped(done)
		emitIdle()
		return
	}

	// Confirm both processes survive the startup window before declaring Live so rapid
	// startup failures (e.g. rejected SRT auth or busy CSI) do not reset backend backoff.
	confirmTimer := time.NewTimer(s.liveConfirmDuration())
	var exitErr error
	var exitedEarly bool
	select {
	case <-ctx.Done():
		confirmTimer.Stop()
		teardown()
		s.markStreamStopped(done)
		emitIdle()
		return
	case <-ffProc.done:
		confirmTimer.Stop()
		teardown()
		exitErr = ffProc.err
		if exitErr == nil {
			exitErr = vidProc.err
		}
		exitedEarly = true
	case <-vidProc.done:
		confirmTimer.Stop()
		teardown()
		exitErr = vidProc.err
		if exitErr == nil {
			exitErr = ffProc.err
		}
		exitedEarly = true
	case <-confirmTimer.C:
	}

	if exitedEarly {
		s.markStreamStopped(done)
		if ctx.Err() != nil {
			emitIdle()
			return
		}
		detail := buildExitDetail(exitErr, vidErr.String(), ffErr.String())
		detail = redactSRTSecrets(detail, cmd)
		s.logger.Warn("stream pipeline exited before live confirmation", "detail", detail)
		if onState != nil {
			onState(protocol.StreamStatusError, detail)
		}
		return
	}

	if ctx.Err() != nil {
		teardown()
		s.markStreamStopped(done)
		emitIdle()
		return
	}

	if onState != nil {
		onState(protocol.StreamStatusLive, "")
	}

	select {
	case <-ctx.Done():
		teardown()
		s.markStreamStopped(done)
		emitIdle()
		return
	case <-ffProc.done:
		teardown()
		exitErr = ffProc.err
		if exitErr == nil {
			exitErr = vidProc.err
		}
	case <-vidProc.done:
		teardown()
		exitErr = vidProc.err
		if exitErr == nil {
			exitErr = ffProc.err
		}
	}

	s.markStreamStopped(done)
	if ctx.Err() != nil {
		emitIdle()
		return
	}

	detail := buildExitDetail(exitErr, vidErr.String(), ffErr.String())
	detail = redactSRTSecrets(detail, cmd)
	s.logger.Warn("stream pipeline exited", "detail", detail)
	if onState != nil {
		onState(protocol.StreamStatusError, detail)
	}
}

func (s *Supervisor) graceDuration() time.Duration {
	if s.gracePeriod > 0 {
		return s.gracePeriod
	}
	return defaultGracePeriod
}

func buildExitDetail(err error, vidStderr, ffStderr string) string {
	parts := make([]string, 0, 3)
	if err != nil {
		parts = append(parts, err.Error())
	}
	if s := strings.TrimSpace(vidStderr); s != "" {
		parts = append(parts, s)
	}
	if s := strings.TrimSpace(ffStderr); s != "" {
		parts = append(parts, s)
	}
	return strings.Join(parts, " ")
}

type managedProc struct {
	pgid int
	done chan struct{}
	err  error
}

func startManagedProc(cmd *exec.Cmd) (*managedProc, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &managedProc{
		pgid: cmd.Process.Pid,
		done: make(chan struct{}),
	}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// terminateProcs signals every process group with SIGTERM, waits up to grace for clean exit,
// then issues SIGKILL to every -pgid (reaping any grandchildren that ignored SIGTERM or outlived
// the group leader) and waits for every cmd.Wait() goroutine to finish.
func terminateProcs(grace time.Duration, procs ...*managedProc) {
	active := make([]*managedProc, 0, len(procs))
	for _, p := range procs {
		if p == nil || p.pgid <= 0 {
			continue
		}
		active = append(active, p)
		_ = syscall.Kill(-p.pgid, syscall.SIGTERM)
	}
	if len(active) == 0 {
		return
	}

	timer := time.NewTimer(grace)
	defer timer.Stop()

waitLoop:
	for _, p := range active {
		select {
		case <-p.done:
		case <-timer.C:
			break waitLoop
		}
	}

	for _, p := range active {
		_ = syscall.Kill(-p.pgid, syscall.SIGKILL)
	}
	for _, p := range active {
		<-p.done
	}
}

// tailBuffer is a concurrency-safe bounded writer retaining only the newest max bytes.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newTailBuffer(maxBytes int) *tailBuffer {
	if maxBytes <= 0 {
		maxBytes = maxStderrBytes
	}
	return &tailBuffer{max: maxBytes}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		return len(p), nil
	}
	if len(b.buf)+len(p) > b.max {
		overflow := len(b.buf) + len(p) - b.max
		copy(b.buf, b.buf[overflow:])
		b.buf = b.buf[:len(b.buf)-overflow]
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// redactSRTSecrets scrubs SRT passphrases, streamids, publish tokens, and exact secret values
// before error details are logged or sent to the control plane.
func redactSRTSecrets(text string, cmd protocol.StartStreamCommand) string {
	if text == "" {
		return ""
	}
	out := rePassphrase.ReplaceAllString(text, "${1}[REDACTED]")
	out = reStreamID.ReplaceAllString(out, "${1}[REDACTED]")
	out = reSRTSecret.ReplaceAllString(out, "${1}[REDACTED]")

	var literals []string
	seen := make(map[string]struct{}, 4)
	addLiteral := func(v string) {
		if v == "" {
			return
		}
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			literals = append(literals, v)
		}
	}
	addLiteral(cmd.SRTPassphrase)
	addLiteral(url.QueryEscape(cmd.SRTPassphrase))
	addLiteral(cmd.PublishToken)
	addLiteral(url.QueryEscape(cmd.PublishToken))

	// Replace longest literals first to avoid partial scrubbing of overlapping values.
	sort.Slice(literals, func(i, j int) bool {
		return len(literals[i]) > len(literals[j])
	})
	for _, secret := range literals {
		out = strings.ReplaceAll(out, secret, "[REDACTED]")
	}
	return out
}
