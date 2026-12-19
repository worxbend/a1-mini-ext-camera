package media

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
)

// Transcoder abstracts ffmpeg invocations so media workflows are cleanly unit-testable.
type Transcoder interface {
	ExtractRTSPFrame(ctx context.Context, rtspURL string) ([]byte, error)
	GenerateThumbnail(ctx context.Context, inputPath, outputPath string) error
	AssembleTimelapse(ctx context.Context, framesDir, outputPath string, fps, displayRotateDeg int) error
	ApplyRotationMetadata(ctx context.Context, inputPath, outputPath string, displayRotateDeg int) error
}

// FFmpeg implements Transcoder using the ffmpeg CLI binary.
type FFmpeg struct {
	Bin string
}

// NewFFmpeg returns an FFmpeg transcoder using bin (defaults to "ffmpeg").
func NewFFmpeg(bin string) *FFmpeg {
	if bin == "" {
		bin = "ffmpeg"
	}
	return &FFmpeg{Bin: bin}
}

func (f *FFmpeg) ExtractRTSPFrame(ctx context.Context, rtspURL string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, f.Bin,
		"-hide_banner", "-loglevel", "error",
		"-rtsp_transport", "tcp",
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
		return nil, fmt.Errorf("ffmpeg rtsp snapshot: %w (%s)", err, errBuf.String())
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
		return fmt.Errorf("ffmpeg thumbnail: %w (%s)", err, errBuf.String())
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
		return fmt.Errorf("ffmpeg assemble timelapse: %w (%s)", err, errBuf.String())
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
		return fmt.Errorf("ffmpeg rotate metadata: %w (%s)", err, errBuf.String())
	}
	return nil
}
