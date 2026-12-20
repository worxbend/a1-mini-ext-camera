package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	rtspRWTimeoutMicros    = "10000000" // 10 seconds
	maxRTSPSnapshotTimeout = 15 * time.Second
)

var urlUserInfoPattern = regexp.MustCompile(`(?i)\b(rtsps?|https?)://[^\s@/]+@`)

// Transcoder abstracts ffmpeg invocations so media workflows are cleanly unit-testable.
type Transcoder interface {
	ExtractRTSPFrame(ctx context.Context, rtspURL string) ([]byte, error)
	GenerateThumbnail(ctx context.Context, inputPath, outputPath string) error
	AssembleTimelapse(ctx context.Context, framesDir, outputPath string, fps, displayRotateDeg int) error
	ApplyRotationMetadata(ctx context.Context, inputPath, outputPath string, displayRotateDeg int) error
}

// FFmpeg implements Transcoder using the ffmpeg CLI binary.
type FFmpeg struct {
	Bin          string
	RedactTokens []string
}

// NewFFmpeg returns an FFmpeg transcoder using bin (defaults to "ffmpeg") and optional secrets to redact from errors.
func NewFFmpeg(bin string, redactTokens ...string) *FFmpeg {
	if bin == "" {
		bin = "ffmpeg"
	}
	tokens := make([]string, 0, len(redactTokens))
	for _, t := range redactTokens {
		if t != "" {
			tokens = append(tokens, t)
		}
	}
	return &FFmpeg{
		Bin:          bin,
		RedactTokens: tokens,
	}
}

func (f *FFmpeg) ExtractRTSPFrame(ctx context.Context, rtspURL string) ([]byte, error) {
	callCtx := ctx
	var cancel context.CancelFunc
	if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > maxRTSPSnapshotTimeout {
		callCtx, cancel = context.WithTimeout(ctx, maxRTSPSnapshotTimeout)
		defer cancel()
	}

	cmd := exec.CommandContext(callCtx, f.Bin,
		"-hide_banner", "-loglevel", "error",
		"-rtsp_transport", "tcp",
		"-rw_timeout", rtspRWTimeoutMicros,
		"-i", rtspURL,
		"-frames:v", "1",
		"-q:v", "3",
		"-f", "image2pipe",
		"-vcodec", "mjpeg",
		"pipe:1",
	)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		redacted := redactFFmpegOutput(errBuf.String(), rtspURL, f.RedactTokens)
		return nil, fmt.Errorf("ffmpeg rtsp snapshot: %w (%s)", err, redacted)
	}
	if out.Len() == 0 {
		return nil, errors.New("ffmpeg rtsp snapshot produced 0-byte JPEG output")
	}
	return out.Bytes(), nil
}

func (f *FFmpeg) GenerateThumbnail(ctx context.Context, inputPath, outputPath string) error {
	cmd := exec.CommandContext(ctx, f.Bin,
		"-hide_banner", "-loglevel", "error", "-y",
		"-i", inputPath,
		"-frames:v", "1",
		"-vf", "scale=480:-2",
		"-q:v", "5",
		outputPath,
	)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg thumbnail: %w (%s)", err, redactFFmpegOutput(errBuf.String(), "", f.RedactTokens))
	}
	return nil
}

func (f *FFmpeg) AssembleTimelapse(ctx context.Context, framesDir, outputPath string, fps, displayRotateDeg int) error {
	if fps < 10 || fps > 60 {
		fps = 24
	}
	pattern := filepath.Join(framesDir, "frame_%06d.jpg")
	args := []string{
		"-hide_banner", "-loglevel", "error", "-y",
		"-framerate", strconv.Itoa(fps),
		"-i", pattern,
		"-c:v", "libx264",
		"-pix_fmt", "yuv420p",
		"-movflags", "+faststart",
		"-preset", "veryfast",
		"-crf", "23",
	}
	if displayRotateDeg == 90 || displayRotateDeg == 270 {
		args = append(args, "-metadata:s:v:0", fmt.Sprintf("rotate=%d", displayRotateDeg))
	}
	args = append(args, outputPath)

	cmd := exec.CommandContext(ctx, f.Bin, args...)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg assemble timelapse: %w (%s)", err, redactFFmpegOutput(errBuf.String(), "", f.RedactTokens))
	}
	return nil
}

func (f *FFmpeg) ApplyRotationMetadata(ctx context.Context, inputPath, outputPath string, displayRotateDeg int) error {
	cmd := exec.CommandContext(ctx, f.Bin,
		"-hide_banner", "-loglevel", "error", "-y",
		"-i", inputPath,
		"-c", "copy",
		"-movflags", "+faststart",
		"-metadata:s:v:0", fmt.Sprintf("rotate=%d", displayRotateDeg),
		outputPath,
	)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg rotate metadata: %w (%s)", err, redactFFmpegOutput(errBuf.String(), "", f.RedactTokens))
	}
	return nil
}

func redactFFmpegOutput(stderr, rtspURL string, extraTokens []string) string {
	s := strings.TrimSpace(stderr)
	if s == "" {
		return ""
	}
	s = urlUserInfoPattern.ReplaceAllString(s, "$1://***@")
	if rtspURL != "" {
		if u, err := url.Parse(rtspURL); err == nil && u.User != nil {
			if pass, ok := u.User.Password(); ok && pass != "" {
				s = strings.ReplaceAll(s, pass, "[REDACTED]")
			}
		}
	}
	for _, tok := range extraTokens {
		if tok != "" {
			s = strings.ReplaceAll(s, tok, "[REDACTED]")
		}
	}
	return s
}
