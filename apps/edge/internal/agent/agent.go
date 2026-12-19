package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/camera"
	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/config"
	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/telemetry"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

// CameraController abstracts camera.Supervisor for clean agent testing.
type CameraController interface {
	StartStream(ctx context.Context, cmd protocol.StartStreamCommand, onState func(protocol.StreamStatus, string)) error
	StopStream()
	ActiveCommand() (protocol.StartStreamCommand, bool)
	IsStreaming() bool
	CaptureStill(ctx context.Context, controls protocol.CameraControls) ([]byte, error)
}

// Agent maintains the outbound WSS control/telemetry link from Pi Zero 2 W to OCI backend.
type Agent struct {
	version       string
	cfg           config.Config
	cam           CameraController
	httpClient    *http.Client
	collectMetric func() protocol.PiTelemetry
	logger        *slog.Logger

	mu             sync.Mutex
	conn           *websocket.Conn
	writeMu        sync.Mutex
	profile        protocol.StreamProfile
	controls       protocol.CameraControls
	thermalStepped bool
}

// New constructs a Pi edge Agent.
func New(version string, cfg config.Config, cam CameraController, logger *slog.Logger) *Agent {
	prof, ok := protocol.PresetProfile(cfg.Camera.DefaultPreset)
	if !ok {
		prof, _ = protocol.PresetProfile("1080p15")
	}
	return &Agent{
		version:       version,
		cfg:           cfg,
		cam:           cam,
		httpClient:    &http.Client{Timeout: 15 * time.Second},
		collectMetric: telemetry.CollectLinux,
		logger:        logger,
		profile:       prof,
		controls:      cfg.Camera.Controls,
	}
}

// Run maintains the WSS connection with jittered exponential backoff until ctx is cancelled.
func (a *Agent) Run(ctx context.Context) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			a.cam.StopStream()
			return
		}
		err := a.connectAndServe(ctx)
		a.cam.StopStream()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			a.logger.Warn("backend WSS disconnected, will reconnect", "error", err, "backoff", backoff.String())
		}
		jitter := time.Duration(rand.Int64N(int64(backoff/2 + 1)))
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff + jitter):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// SendPrinterState forwards a normalized Bambu Lab A1 mini telemetry snapshot to OCI.
func (a *Agent) SendPrinterState(state protocol.PrinterState) {
	_ = a.sendEnvelope(protocol.TypePrinterState, "", state)
}

func (a *Agent) connectAndServe(ctx context.Context) error {
	wsURL, err := buildWSURL(a.cfg.Backend.URL, "/agent/v1/ws")
	if err != nil {
		return err
	}

	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	conn, _, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer " + a.cfg.Backend.Token},
		},
	})
	cancel()
	if err != nil {
		return fmt.Errorf("dial %s: %w", wsURL, err)
	}
	defer func() { _ = conn.CloseNow() }()

	a.mu.Lock()
	a.conn = conn
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		if a.conn == conn {
			a.conn = nil
		}
		a.mu.Unlock()
	}()

	hostname, _ := os.Hostname()
	if err := a.sendEnvelope(protocol.TypeHello, "", protocol.HelloPayload{
		EdgeVersion:  a.version,
		Hostname:     hostname,
		Arch:         runtime.GOARCH,
		CameraModel:  "M12-CSI",
		PrinterBound: a.cfg.Printer.Enabled,
	}); err != nil {
		return err
	}
	a.logger.Info("connected to OCI backend WSS", "url", wsURL)

	sessCtx, sessCancel := context.WithCancel(ctx)
	defer sessCancel()

	go a.telemetryLoop(sessCtx)

	for {
		_, data, err := conn.Read(sessCtx)
		if err != nil {
			return err
		}
		var env protocol.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}
		go a.handleCommand(sessCtx, env)
	}
}

func (a *Agent) telemetryLoop(ctx context.Context) {
	interval := time.Duration(max(a.cfg.Telemetry.IntervalSec, 1)) * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m := a.collectMetric()
			if cmd, active := a.cam.ActiveCommand(); active {
				m.StreamBitrateK = cmd.Profile.BitrateKbps
				m.StreamFPS = float64(cmd.Profile.FPS)
			}
			a.checkThermalGuardrail(ctx, m)
			_ = a.sendEnvelope(protocol.TypeTelemetry, "", m)
		}
	}
}

func (a *Agent) checkThermalGuardrail(ctx context.Context, m protocol.PiTelemetry) {
	if m.CPUTempC <= 0 {
		return
	}
	a.mu.Lock()
	alreadyStepped := a.thermalStepped
	if m.CPUTempC < a.cfg.Thermal.WarnTempC {
		a.thermalStepped = false
	}
	a.mu.Unlock()

	if m.CPUTempC >= a.cfg.Thermal.StepDownTempC && !alreadyStepped {
		if activeCmd, streaming := a.cam.ActiveCommand(); streaming {
			lowProf, _ := protocol.PresetProfile("480p15")
			if activeCmd.Profile.Width > lowProf.Width {
				a.mu.Lock()
				a.thermalStepped = true
				a.mu.Unlock()
				a.logger.Warn("thermal step-down triggered on passively cooled Pi Zero 2 W", "cpu_temp_c", m.CPUTempC)
				activeCmd.Profile = lowProf
				_ = a.cam.StartStream(ctx, activeCmd, a.emitStreamState)
			}
		}
	}
}

func (a *Agent) handleCommand(ctx context.Context, env protocol.Envelope) {
	switch env.Type {
	case protocol.TypeStartStream:
		var cmd protocol.StartStreamCommand
		if err := env.DecodePayload(&cmd); err != nil {
			_ = a.sendEnvelope(protocol.TypeError, env.RequestID, protocol.ErrorPayload{Code: "bad_payload", Message: err.Error()})
			return
		}
		a.mu.Lock()
		a.profile = cmd.Profile
		a.controls = cmd.Controls
		a.mu.Unlock()
		if err := a.cam.StartStream(ctx, cmd, a.emitStreamState); err != nil {
			a.emitStreamState(protocol.StreamStatusError, err.Error())
		}

	case protocol.TypeStopStream:
		a.cam.StopStream()
		a.emitStreamState(protocol.StreamStatusIdle, "")

	case protocol.TypeUpdateControls:
		var upd protocol.UpdateControlsCommand
		if err := env.DecodePayload(&upd); err != nil {
			return
		}
		a.mu.Lock()
		a.profile = upd.Profile
		a.controls = upd.Controls
		a.mu.Unlock()
		if activeCmd, streaming := a.cam.ActiveCommand(); streaming {
			activeCmd.Profile = upd.Profile
			activeCmd.Controls = upd.Controls
			if err := a.cam.StartStream(ctx, activeCmd, a.emitStreamState); err != nil {
				a.emitStreamState(protocol.StreamStatusError, err.Error())
			}
		}

	case protocol.TypeCaptureFrame:
		var cmd protocol.CaptureFrameCommand
		if err := env.DecodePayload(&cmd); err != nil {
			return
		}
		jpegBytes, err := a.cam.CaptureStill(ctx, cmd.Controls)
		if errors.Is(err, camera.ErrBusyStreaming) {
			_ = a.sendEnvelope(protocol.TypeFrameResult, env.RequestID, protocol.FrameResultPayload{
				Status: "busy_streaming",
				Detail: err.Error(),
			})
			return
		}
		if err != nil {
			_ = a.sendEnvelope(protocol.TypeFrameResult, env.RequestID, protocol.FrameResultPayload{
				Status: "error",
				Detail: err.Error(),
			})
			return
		}
		if err := a.uploadFrame(ctx, cmd.UploadToken, jpegBytes); err != nil {
			a.logger.Warn("frame upload failed", "error", err)
			_ = a.sendEnvelope(protocol.TypeFrameResult, env.RequestID, protocol.FrameResultPayload{
				Status: "error",
				Detail: err.Error(),
			})
			return
		}
		_ = a.sendEnvelope(protocol.TypeFrameResult, env.RequestID, protocol.FrameResultPayload{Status: "uploaded"})
	}
}

func (a *Agent) emitStreamState(status protocol.StreamStatus, detail string) {
	_ = a.sendEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{
		Status: status,
		Detail: detail,
	})
}

func (a *Agent) uploadFrame(ctx context.Context, uploadToken string, jpegBytes []byte) error {
	endpoint := strings.TrimRight(a.cfg.Backend.URL, "/") + "/agent/v1/frames"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(jpegBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "image/jpeg")
	req.Header.Set("X-Upload-Token", uploadToken)

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("frame upload http %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (a *Agent) sendEnvelope(msgType protocol.MessageType, requestID string, payload any) error {
	a.mu.Lock()
	conn := a.conn
	a.mu.Unlock()
	if conn == nil {
		return errors.New("not connected")
	}
	env, err := protocol.NewEnvelope(msgType, requestID, payload)
	if err != nil {
		return err
	}
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return conn.Write(ctx, websocket.MessageText, b)
}

func buildWSURL(backendHTTPURL, path string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(backendHTTPURL))
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("unsupported backend scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	return u.String(), nil
}
