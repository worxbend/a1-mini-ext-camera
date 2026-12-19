package camera

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

// ErrBusyStreaming is returned by CaptureStill when rpicam-vid currently holds the CSI camera.
var ErrBusyStreaming = errors.New("busy_streaming: CSI camera held by live stream")

// Supervisor enforces the Single-CSI-Owner invariant on Raspberry Pi Zero 2 W:
// rpicam-still is never invoked while rpicam-vid owns the CSI device.
type Supervisor struct {
	rpicamVidBin   string
	rpicamStillBin string
	ffmpegBin      string
	logger         *slog.Logger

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
	return &Supervisor{
		rpicamVidBin:   rpicamVidBin,
		rpicamStillBin: rpicamStillBin,
		ffmpegBin:      ffmpegBin,
		logger:         logger,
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

	// Ensure previous CSI owner exits completely before starting a new one.
	s.StopStream()

	s.mu.Lock()
	ctx, cancel := context.WithCancel(parentCtx)
	done := make(chan struct{})
	cmdCopy := cmd
	s.streaming = true
	s.activeCmd = &cmdCopy
	s.cancelStream = cancel
	s.streamDone = done
	s.mu.Unlock()

	if onState != nil {
		onState(protocol.StreamStatusStarting, "")
	}

	go s.runPipeline(ctx, done, cmdCopy, srtURL, onState)
	return nil
}

// StopStream halts the active capture pipeline and waits for CSI release.
func (s *Supervisor) StopStream() {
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
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.streaming {
		return nil, ErrBusyStreaming
	}
	if err := controls.Validate(); err != nil {
		return nil, err
	}

	capCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(capCtx, s.rpicamStillBin, BuildRpicamStillArgs(controls)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("rpicam-still failed: %w (%s)", err, errBuf.String())
	}
	if out.Len() == 0 {
		return nil, errors.New("rpicam-still produced empty output")
	}
	return out.Bytes(), nil
}

func (s *Supervisor) runPipeline(ctx context.Context, done chan struct{}, cmd protocol.StartStreamCommand, srtURL string, onState func(protocol.StreamStatus, string)) {
	defer func() {
		s.mu.Lock()
		s.streaming = false
		s.activeCmd = nil
		s.streamDone = nil
		s.mu.Unlock()
		close(done)
	}()

	vid := exec.Command(s.rpicamVidBin, BuildRpicamVidArgs(cmd.Profile, cmd.Controls)...)
	vid.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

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

	pipeOut, err := vid.StdoutPipe()
	if err != nil {
		if onState != nil {
			onState(protocol.StreamStatusError, err.Error())
		}
		return
	}
	ff.Stdin = pipeOut

	var vidErr, ffErr bytes.Buffer
	vid.Stderr = &vidErr
	ff.Stderr = &ffErr

	if err := ff.Start(); err != nil {
		if onState != nil {
			onState(protocol.StreamStatusError, fmt.Sprintf("start ffmpeg: %v", err))
		}
		return
	}
	if err := vid.Start(); err != nil {
		killProcessGroup(ff)
		_ = ff.Wait()
		if onState != nil {
			onState(protocol.StreamStatusError, fmt.Sprintf("start rpicam-vid: %v", err))
		}
		return
	}

	if onState != nil {
		onState(protocol.StreamStatusLive, "")
	}

	waitDone := make(chan error, 1)
	go func() {
		errFF := ff.Wait()
		killProcessGroup(vid)
		errVid := vid.Wait()
		if errFF != nil {
			waitDone <- errFF
		} else {
			waitDone <- errVid
		}
	}()

	select {
	case <-ctx.Done():
		killProcessGroup(vid)
		killProcessGroup(ff)
		<-waitDone
		if onState != nil {
			onState(protocol.StreamStatusIdle, "")
		}
	case err := <-waitDone:
		if ctx.Err() != nil {
			if onState != nil {
				onState(protocol.StreamStatusIdle, "")
			}
			return
		}
		detail := ""
		if err != nil {
			detail = fmt.Sprintf("%v %s %s", err, vidErr.String(), ffErr.String())
		}
		s.logger.Warn("stream pipeline exited", "detail", detail)
		if onState != nil {
			onState(protocol.StreamStatusError, detail)
		}
	}
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err == nil && pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		time.Sleep(150 * time.Millisecond)
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		return
	}
	_ = cmd.Process.Kill()
}
