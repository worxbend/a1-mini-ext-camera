package camera

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

const (
	maxStderrBytes      = 8 * 1024
	defaultGracePeriod  = 300 * time.Millisecond
	defaultStillTimeout = 10 * time.Second
	defaultWaitDelay    = 2 * time.Second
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
	rpicamVidBin   string
	rpicamStillBin string
	ffmpegBin      string
	logger         *slog.Logger
	gracePeriod    time.Duration
	stillTimeout   time.Duration

	// opMu serializes CSI hardware operations (StartStream, StopStream, CaptureStill)
	// so rpicam-vid and rpicam-still never overlap.
	opMu sync.Mutex

	// mu protects short-lived state reads/writes only so IsStreaming/ActiveCommand never stall.
	mu           sync.Mutex
	streaming    bool
	activeCmd    *protocol.StartStreamCommand
	cancelStream context.CancelFunc
	streamDone   chan struct{}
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
		rpicamVidBin:   rpicamVidBin,
		rpicamStillBin: rpicamStillBin,
		ffmpegBin:      ffmpegBin,
		logger:         logger,
		gracePeriod:    defaultGracePeriod,
		stillTimeout:   defaultStillTimeout,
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
	if cmd.SRTAddress == "" {
		return "", errors.New("missing srt_address")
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
	return fmt.Sprintf("srt://%s?%s", cmd.SRTAddress, q.Encode()), nil
}

// StartStream stops any running stream and starts `rpicam-vid | ffmpeg -> srt://...`.
func (s *Supervisor) StartStream(parentCtx context.Context, cmd protocol.StartStreamCommand, onState func(protocol.StreamStatus, string)) error {
	if err := cmd.Profile.Validate(); err != nil {
		return err
	}
	if err := cmd.Controls.Validate(); err != nil {
		return err
	}
	srtURL, err := BuildSRTURL(cmd)
	if err != nil {
		return err
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	// Ensure previous CSI owner exits completely before starting a new one.
	s.stopStreamLocked()

	if err := parentCtx.Err(); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(parentCtx)
	done := make(chan struct{})
	cmdCopy := cmd

	s.mu.Lock()
	s.streaming = true
	s.activeCmd = &cmdCopy
	s.cancelStream = cancel
	s.streamDone = done
	s.mu.Unlock()

	if onState != nil {
		onState(protocol.StreamStatusStarting, "")
	}

	go s.runPipeline(ctx, cancel, done, cmdCopy, srtURL, onState)
	return nil
}

// StopStream halts the active capture pipeline and waits for CSI release.
func (s *Supervisor) StopStream() {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.stopStreamLocked()
}

func (s *Supervisor) stopStreamLocked() {
	s.mu.Lock()
	cancel := s.cancelStream
	done := s.streamDone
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
	s.opMu.Lock()
	defer s.opMu.Unlock()

	if s.IsStreaming() {
		return nil, ErrBusyStreaming
	}
	if err := controls.Validate(); err != nil {
		return nil, err
	}

	timeout := s.stillTimeout
	if timeout <= 0 {
		timeout = defaultStillTimeout
	}
	capCtx, cancel := context.WithTimeout(ctx, timeout)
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

func (s *Supervisor) runPipeline(ctx context.Context, cancel context.CancelFunc, done chan struct{}, cmd protocol.StartStreamCommand, srtURL string, onState func(protocol.StreamStatus, string)) {
	defer func() {
		cancel()
		s.mu.Lock()
		if s.streamDone == done {
			s.streaming = false
			s.activeCmd = nil
			s.cancelStream = nil
			s.streamDone = nil
		}
		s.mu.Unlock()
		close(done)
	}()

	if ctx.Err() != nil {
		if onState != nil {
			onState(protocol.StreamStatusIdle, "")
		}
		return
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		if onState != nil {
			onState(protocol.StreamStatusError, err.Error())
		}
		return
	}

	vid := exec.Command(s.rpicamVidBin, BuildRpicamVidArgs(cmd.Profile, cmd.Controls)...)
	vid.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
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
	ff.Stdin = pr

	vidErr := newTailBuffer(maxStderrBytes)
	ffErr := newTailBuffer(maxStderrBytes)
	vid.Stderr = vidErr
	ff.Stderr = ffErr

	if ctx.Err() != nil {
		_ = pr.Close()
		_ = pw.Close()
		if onState != nil {
			onState(protocol.StreamStatusIdle, "")
		}
		return
	}

	ffProc, err := startManagedProc(ff)
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		detail := redactSRTSecrets(fmt.Sprintf("start ffmpeg: %v", err), cmd)
		s.logger.Warn("stream pipeline failed to start ffmpeg", "detail", detail)
		if onState != nil {
			onState(protocol.StreamStatusError, detail)
		}
		return
	}
	_ = pr.Close()

	if ctx.Err() != nil {
		_ = pw.Close()
		terminateProcs(s.graceDuration(), ffProc)
		if onState != nil {
			onState(protocol.StreamStatusIdle, "")
		}
		return
	}

	vidProc, err := startManagedProc(vid)
	if err != nil {
		_ = pw.Close()
		terminateProcs(s.graceDuration(), ffProc)
		detail := redactSRTSecrets(fmt.Sprintf("start rpicam-vid: %v", err), cmd)
		s.logger.Warn("stream pipeline failed to start rpicam-vid", "detail", detail)
		if onState != nil {
			onState(protocol.StreamStatusError, detail)
		}
		return
	}
	_ = pw.Close()

	var teardownOnce sync.Once
	teardown := func() {
		teardownOnce.Do(func() {
			terminateProcs(s.graceDuration(), vidProc, ffProc)
		})
	}
	defer teardown()

	if ctx.Err() != nil {
		teardown()
		if onState != nil {
			onState(protocol.StreamStatusIdle, "")
		}
		return
	}

	if onState != nil {
		onState(protocol.StreamStatusLive, "")
	}

	var exitErr error
	select {
	case <-ctx.Done():
		teardown()
		if onState != nil {
			onState(protocol.StreamStatusIdle, "")
		}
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

	if ctx.Err() != nil {
		if onState != nil {
			onState(protocol.StreamStatusIdle, "")
		}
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
