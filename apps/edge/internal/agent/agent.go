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
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/camera"
	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/config"
	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/telemetry"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

const (
	defaultPingInterval         = 15 * time.Second
	defaultPongTimeout          = 5 * time.Second
	defaultBaseBackoff          = time.Second
	defaultMaxBackoff           = 30 * time.Second
	defaultBackoffHeartbeatTick = 5 * time.Second
	defaultCaptureConcurrency   = 2
	maxControlQueueLen          = 64
	defaultThermalHotSamples    = 3
	defaultThermalCoolSamples   = 3
	defaultThermalCooldown      = 30 * time.Second
	thermalCoolHysteresisC      = 2.0
	defaultPublishTokenMaxAge   = 4 * time.Minute
	minLivenessTimeout          = 25 * time.Second
)

// CameraController abstracts camera.Supervisor for clean agent testing.
type CameraController interface {
	StartStream(ctx context.Context, cmd protocol.StartStreamCommand, onState func(protocol.StreamStatus, string)) error
	StopStream()
	ActiveCommand() (protocol.StartStreamCommand, bool)
	IsStreaming() bool
	CaptureStill(ctx context.Context, controls protocol.CameraControls) ([]byte, error)
}

// LivenessChecker is optionally implemented by a CameraController (e.g. camera.Supervisor)
// to report whether CSI hardware operations are healthy.
type LivenessChecker interface {
	CheckLiveness() error
}

// Agent maintains the outbound WSS control/telemetry link from Pi Zero 2 W to OCI backend.
type Agent struct {
	version       string
	cfg           config.Config
	cam           CameraController
	httpClient    *http.Client
	collectMetric func(context.Context) protocol.PiTelemetry
	logger        *slog.Logger

	pingInterval       time.Duration
	pongTimeout        time.Duration
	baseBackoff        time.Duration
	maxBackoff         time.Duration
	telemetryInterval  time.Duration
	captureConcurrency int
	thermalHotSamples  int
	thermalCoolSamples int
	thermalCooldown    time.Duration
	publishTokenMaxAge time.Duration
	livenessMaxAge     time.Duration
	now                func() time.Time
	onBackoff          func(time.Duration) // optional test hook

	lastHeartbeat   atomic.Pointer[time.Time]
	suppressCamIdle atomic.Bool
	camIdleSeq      atomic.Uint64

	// streamMu serializes camera stream mutations (start/stop/update/thermal step-down/restore)
	// so concurrent control commands and thermal transitions never race.
	streamMu sync.Mutex

	mu                   sync.Mutex
	conn                 *websocket.Conn
	sessCtx              context.Context
	writeMu              sync.Mutex
	profile              protocol.StreamProfile
	controls             protocol.CameraControls
	publishTokenIssuedAt time.Time
	thermalStepped       bool
	thermalSteppedAt     time.Time
	hotStreak            int
	coolStreak           int
	lastPrinterState     *protocol.PrinterState
	printerSnapshot      func() (protocol.PrinterState, bool)
}

// New constructs a Pi edge Agent.
func New(version string, cfg config.Config, cam CameraController, logger *slog.Logger) *Agent {
	prof, ok := protocol.PresetProfile(cfg.Camera.DefaultPreset)
	if !ok {
		prof, _ = protocol.PresetProfile("1080p15")
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	var transport http.RoundTripper
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = dt.Clone()
	}
	a := &Agent{
		version:            version,
		cfg:                cfg,
		cam:                cam,
		httpClient:         &http.Client{Timeout: 15 * time.Second, Transport: transport},
		collectMetric:      telemetry.CollectLinuxContext,
		logger:             logger,
		pingInterval:       defaultPingInterval,
		pongTimeout:        defaultPongTimeout,
		baseBackoff:        defaultBaseBackoff,
		maxBackoff:         defaultMaxBackoff,
		telemetryInterval:  time.Duration(max(cfg.Telemetry.IntervalSec, 1)) * time.Second,
		captureConcurrency: defaultCaptureConcurrency,
		thermalHotSamples:  defaultThermalHotSamples,
		thermalCoolSamples: defaultThermalCoolSamples,
		thermalCooldown:    defaultThermalCooldown,
		publishTokenMaxAge: defaultPublishTokenMaxAge,
		now:                time.Now,
		profile:            prof,
		controls:           cfg.Camera.Controls,
	}
	a.touchHeartbeat()
	return a
}

// SetPrinterSnapshot registers a snapshot callback (e.g. bambu.Client.Snapshot) so
// WSS reconnects replay the latest read-only printer state immediately after hello.
func (a *Agent) SetPrinterSnapshot(fn func() (protocol.PrinterState, bool)) {
	a.mu.Lock()
	a.printerSnapshot = fn
	a.mu.Unlock()
}

// CheckLiveness verifies that Agent's main/telemetry loops are making forward progress
// and that the camera supervisor's CSI mutex has not been held past its safety limit.
// Safe to call concurrently and never blocks on CSI or stream locks.
func (a *Agent) CheckLiveness() error {
	if last := a.lastHeartbeat.Load(); last != nil {
		limit := a.livenessTimeout()
		if age := a.nowTime().Sub(*last); age > limit {
			return fmt.Errorf("agent heartbeat stale for %s (limit %s)", age.Round(time.Millisecond), limit)
		}
	}
	if lc, ok := a.cam.(LivenessChecker); ok {
		if err := lc.CheckLiveness(); err != nil {
			return err
		}
	}
	return nil
}

func (a *Agent) touchHeartbeat() {
	now := a.nowTime()
	a.lastHeartbeat.Store(&now)
}

func (a *Agent) nowTime() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *Agent) livenessTimeout() time.Duration {
	if a.livenessMaxAge > 0 {
		return a.livenessMaxAge
	}
	tInt := a.telemetryInterval
	if tInt <= 0 {
		tInt = time.Duration(max(a.cfg.Telemetry.IntervalSec, 1)) * time.Second
	}
	pInt := a.pingInterval
	if pInt <= 0 {
		pInt = defaultPingInterval
	}
	return max(min(tInt, pInt)*3, minLivenessTimeout)
}

// Run maintains the WSS connection with jittered exponential backoff until ctx is cancelled.
func (a *Agent) Run(ctx context.Context) {
	base := a.baseBackoff
	if base <= 0 {
		base = defaultBaseBackoff
	}
	maxB := a.maxBackoff
	if maxB < base {
		maxB = defaultMaxBackoff
	}

	backoff := base
	for {
		a.touchHeartbeat()
		if ctx.Err() != nil {
			a.stopStreamSafe()
			return
		}
		helloDone, err := a.connectAndServe(ctx)
		a.stopStreamSafe()
		a.touchHeartbeat()
		if ctx.Err() != nil {
			return
		}
		if helloDone {
			backoff = base
		}
		if err != nil {
			a.logger.Warn("backend WSS disconnected, will reconnect", "error", err, "backoff", backoff.String())
		}
		if a.onBackoff != nil {
			a.onBackoff(backoff)
		}
		jitter := time.Duration(rand.Int64N(int64(backoff/2 + 1)))
		if !a.waitBackoff(ctx, backoff+jitter) {
			return
		}
		backoff = min(backoff*2, maxB)
	}
}

func (a *Agent) waitBackoff(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	hbTicker := time.NewTicker(defaultBackoffHeartbeatTick)
	defer hbTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			a.touchHeartbeat()
			return true
		case <-hbTicker.C:
			a.touchHeartbeat()
		}
	}
}

func (a *Agent) stopStreamSafe() {
	a.streamMu.Lock()
	defer a.streamMu.Unlock()
	a.cam.StopStream()
	a.mu.Lock()
	a.publishTokenIssuedAt = time.Time{}
	a.mu.Unlock()
}

// SendPrinterState caches and forwards a normalized Bambu Lab A1 mini telemetry snapshot to OCI.
func (a *Agent) SendPrinterState(state protocol.PrinterState) {
	stateCopy := state
	a.mu.Lock()
	a.lastPrinterState = &stateCopy
	a.mu.Unlock()
	_ = a.sendEnvelope(protocol.TypePrinterState, "", state)
}

func (a *Agent) connectAndServe(ctx context.Context) (helloDone bool, err error) {
	wsURL, err := buildWSURL(a.cfg.Backend.URL, "/agent/v1/ws")
	if err != nil {
		return false, err
	}

	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	conn, resp, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer " + a.cfg.Backend.Token},
		},
	})
	cancel()
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return false, fmt.Errorf("dial %s: %w", wsURL, err)
	}

	sessCtx, sessCancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	ctrlQ := newControlQueue()

	defer func() {
		sessCancel()
		ctrlQ.close()
		_ = conn.CloseNow()
		wg.Wait()
		a.mu.Lock()
		if a.conn == conn {
			a.conn = nil
			a.sessCtx = nil
		}
		a.mu.Unlock()
	}()

	hostname, _ := os.Hostname()
	if err := a.sendEnvelopeOn(conn, sessCtx, protocol.TypeHello, "", protocol.HelloPayload{
		EdgeVersion:  a.version,
		Hostname:     hostname,
		Arch:         runtime.GOARCH,
		CameraModel:  "M12-CSI",
		PrinterBound: a.cfg.Printer.Enabled,
	}); err != nil {
		return false, err
	}
	helloDone = true
	a.touchHeartbeat()
	a.logger.Info("connected to OCI backend WSS", "url", wsURL)

	// Publish a.conn/a.sessCtx and perform post-hello printer state replay under
	// a.writeMu so concurrent SendPrinterState calls cannot overtake TypeHello or
	// race ahead of the initial replay.
	a.writeMu.Lock()
	a.mu.Lock()
	a.conn = conn
	a.sessCtx = sessCtx
	snapFn := a.printerSnapshot
	cached := a.lastPrinterState
	a.mu.Unlock()

	var st protocol.PrinterState
	var hasState bool
	if snapFn != nil {
		st, hasState = snapFn()
	}
	if !hasState && cached != nil {
		st, hasState = *cached, true
	}
	var replayErr error
	if hasState {
		replayErr = a.writeEnvelopeLocked(conn, sessCtx, protocol.TypePrinterState, "", st)
	}
	a.writeMu.Unlock()
	if replayErr != nil {
		return helloDone, replayErr
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		a.telemetryLoop(sessCtx, sessCancel)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		a.pingLoop(sessCtx, sessCancel, conn)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		a.controlWorker(sessCtx, ctrlQ)
	}()

	capLimit := a.captureConcurrency
	if capLimit <= 0 {
		capLimit = defaultCaptureConcurrency
	}
	captureSem := make(chan struct{}, capLimit)

	for {
		_, data, err := conn.Read(sessCtx)
		if err != nil {
			return helloDone, err
		}
		a.touchHeartbeat()
		var env protocol.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}

		switch env.Type {
		case protocol.TypeStartStream, protocol.TypeStopStream, protocol.TypeUpdateControls:
			ctrlQ.push(env)

		case protocol.TypeCaptureFrame:
			select {
			case captureSem <- struct{}{}:
				wg.Add(1)
				go func(e protocol.Envelope) {
					defer wg.Done()
					defer func() { <-captureSem }()
					a.handleCaptureFrame(sessCtx, e)
				}(env)
			default:
				_ = a.sendEnvelope(protocol.TypeFrameResult, env.RequestID, protocol.FrameResultPayload{
					Status: protocol.FrameResultError,
					Detail: "capture queue busy",
				})
			}
		}
	}
}

func (a *Agent) pingLoop(ctx context.Context, cancel context.CancelFunc, conn *websocket.Conn) {
	interval := a.pingInterval
	if interval <= 0 {
		interval = defaultPingInterval
	}
	timeout := a.pongTimeout
	if timeout <= 0 {
		timeout = defaultPongTimeout
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pingCtx, pingCancel := context.WithTimeout(ctx, timeout)
			err := conn.Ping(pingCtx)
			pingCancel()
			if err != nil {
				if ctx.Err() == nil {
					a.logger.Warn("backend WSS keepalive ping failed, closing session", "error", err)
					cancel()
				}
				return
			}
			a.touchHeartbeat()
		}
	}
}

func (a *Agent) telemetryLoop(ctx context.Context, cancel context.CancelFunc) {
	interval := a.telemetryInterval
	if interval <= 0 {
		interval = time.Duration(max(a.cfg.Telemetry.IntervalSec, 1)) * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m := a.collectMetric(ctx)
			if ctx.Err() != nil {
				return
			}
			a.checkThermalGuardrail(ctx, m)
			if cmd, active := a.cam.ActiveCommand(); active {
				m.StreamBitrateK = cmd.Profile.BitrateKbps
				m.StreamFPS = float64(cmd.Profile.FPS)
			}
			if err := a.sendEnvelope(protocol.TypeTelemetry, "", m); err != nil {
				if ctx.Err() == nil {
					a.logger.Warn("telemetry write failed, closing session", "error", err)
					cancel()
				}
				return
			}
			a.touchHeartbeat()
		}
	}
}

func (a *Agent) controlWorker(ctx context.Context, q *controlQueue) {
	for {
		env, ok := q.pop(ctx)
		if !ok {
			return
		}
		a.handleControlCommand(ctx, env)
	}
}

func (a *Agent) publishTokenExpired() bool {
	maxAge := a.publishTokenMaxAge
	if maxAge <= 0 {
		maxAge = defaultPublishTokenMaxAge
	}
	a.mu.Lock()
	issuedAt := a.publishTokenIssuedAt
	a.mu.Unlock()
	if issuedAt.IsZero() {
		return true
	}
	return a.now().Sub(issuedAt) >= maxAge
}

func (a *Agent) checkThermalGuardrail(ctx context.Context, m protocol.PiTelemetry) {
	if m.CPUTempC <= 0 && !m.ThrottledNow {
		a.mu.Lock()
		stepped := a.thermalStepped
		if !stepped {
			a.hotStreak = 0
		}
		a.mu.Unlock()
		if !stepped {
			return
		}
	}

	hotRequired := a.thermalHotSamples
	if hotRequired <= 0 {
		hotRequired = defaultThermalHotSamples
	}
	coolRequired := a.thermalCoolSamples
	if coolRequired <= 0 {
		coolRequired = defaultThermalCoolSamples
	}

	isHot := m.ThrottledNow || (m.CPUTempC > 0 && m.CPUTempC >= a.cfg.Thermal.StepDownTempC)
	coolThreshold := a.cfg.Thermal.WarnTempC - thermalCoolHysteresisC
	isCool := !m.ThrottledNow && (m.CPUTempC <= 0 || m.CPUTempC <= coolThreshold)

	a.streamMu.Lock()
	defer a.streamMu.Unlock()

	a.mu.Lock()
	stepped := a.thermalStepped
	if !stepped {
		a.coolStreak = 0
		if isHot {
			a.hotStreak++
		} else {
			a.hotStreak = 0
		}
		shouldStepDown := a.hotStreak >= hotRequired
		a.mu.Unlock()

		if !shouldStepDown {
			return
		}
		activeCmd, streaming := a.cam.ActiveCommand()
		lowProf, _ := protocol.PresetProfile("480p15")
		if !streaming || !profileExceeds(activeCmd.Profile, lowProf) {
			a.mu.Lock()
			a.thermalStepped = true
			a.thermalSteppedAt = a.now()
			a.hotStreak = 0
			a.coolStreak = 0
			a.mu.Unlock()
			a.logger.Warn("thermal guardrail latched on passively cooled Pi Zero 2 W",
				"cpu_temp_c", m.CPUTempC,
				"throttled_now", m.ThrottledNow,
				"streaming", streaming,
			)
			return
		}

		if a.publishTokenExpired() {
			a.mu.Lock()
			a.thermalStepped = true
			a.thermalSteppedAt = a.now()
			a.hotStreak = 0
			a.coolStreak = 0
			a.publishTokenIssuedAt = time.Time{}
			a.mu.Unlock()
			a.stopStreamSuppressed()
			a.emitStreamState(protocol.StreamStatusIdle, "token_refresh")
			a.logger.Warn("thermal step-down requested publish token refresh on passively cooled Pi Zero 2 W",
				"cpu_temp_c", m.CPUTempC,
				"throttled_now", m.ThrottledNow,
				"profile", lowProf.Preset,
			)
			return
		}

		stepCmd := activeCmd
		stepCmd.Profile = lowProf
		if err := a.cam.StartStream(ctx, stepCmd, a.onCameraStreamState); err != nil {
			a.logger.Warn("thermal step-down failed to restart stream", "cpu_temp_c", m.CPUTempC, "throttled", m.ThrottledNow, "error", err)
			return
		}

		a.mu.Lock()
		a.thermalStepped = true
		a.thermalSteppedAt = a.now()
		a.hotStreak = 0
		a.coolStreak = 0
		a.mu.Unlock()
		a.logger.Warn("thermal step-down triggered on passively cooled Pi Zero 2 W",
			"cpu_temp_c", m.CPUTempC,
			"throttled_now", m.ThrottledNow,
			"profile", lowProf.Preset,
		)
		return
	}

	// Currently stepped down: require consecutive cool samples AND cooldown before restoring.
	a.hotStreak = 0
	if !isCool {
		a.coolStreak = 0
		a.mu.Unlock()
		return
	}
	a.coolStreak++
	cooldownElapsed := a.now().Sub(a.thermalSteppedAt) >= a.thermalCooldown
	shouldRecover := a.coolStreak >= coolRequired && cooldownElapsed
	desiredProfile := a.profile
	desiredControls := a.controls
	a.mu.Unlock()

	if !shouldRecover {
		return
	}

	activeCmd, streaming := a.cam.ActiveCommand()
	if !streaming {
		a.mu.Lock()
		a.thermalStepped = false
		a.coolStreak = 0
		a.hotStreak = 0
		a.mu.Unlock()
		a.logger.Info("thermal guardrail cleared while idle", "cpu_temp_c", m.CPUTempC)
		return
	}

	if activeCmd.Profile != desiredProfile || activeCmd.Controls != desiredControls {
		if a.publishTokenExpired() {
			a.mu.Lock()
			a.thermalStepped = false
			a.coolStreak = 0
			a.hotStreak = 0
			a.publishTokenIssuedAt = time.Time{}
			a.mu.Unlock()
			a.stopStreamSuppressed()
			a.emitStreamState(protocol.StreamStatusIdle, "token_refresh")
			a.logger.Info("thermal guardrail cleared, requested publish token refresh to restore profile",
				"cpu_temp_c", m.CPUTempC,
				"profile", desiredProfile.Preset,
			)
			return
		}
		restoreCmd := activeCmd
		restoreCmd.Profile = desiredProfile
		restoreCmd.Controls = desiredControls
		if err := a.cam.StartStream(ctx, restoreCmd, a.onCameraStreamState); err != nil {
			a.logger.Warn("thermal recovery failed to restore desired profile", "cpu_temp_c", m.CPUTempC, "error", err)
			return
		}
	}

	a.mu.Lock()
	a.thermalStepped = false
	a.coolStreak = 0
	a.hotStreak = 0
	a.mu.Unlock()
	a.logger.Info("thermal guardrail cleared, restored desired stream profile",
		"cpu_temp_c", m.CPUTempC,
		"profile", desiredProfile.Preset,
	)
}

func profileExceeds(p, limit protocol.StreamProfile) bool {
	pPixelRate := int64(p.Width) * int64(p.Height) * int64(p.FPS)
	limitPixelRate := int64(limit.Width) * int64(limit.Height) * int64(limit.FPS)
	return pPixelRate > limitPixelRate || p.BitrateKbps > limit.BitrateKbps
}

func clampProfileForThermal(desired protocol.StreamProfile, thermalStepped bool) protocol.StreamProfile {
	if !thermalStepped {
		return desired
	}
	lowProf, _ := protocol.PresetProfile("480p15")
	if profileExceeds(desired, lowProf) {
		return lowProf
	}
	return desired
}

func (a *Agent) handleControlCommand(ctx context.Context, env protocol.Envelope) {
	switch env.Type {
	case protocol.TypeStartStream:
		var cmd protocol.StartStreamCommand
		if err := env.DecodePayload(&cmd); err != nil {
			_ = a.sendEnvelope(protocol.TypeError, env.RequestID, protocol.ErrorPayload{Code: "bad_payload", Message: err.Error()})
			return
		}
		if err := cmd.Validate(); err != nil {
			_ = a.sendEnvelope(protocol.TypeError, env.RequestID, protocol.ErrorPayload{Code: "invalid_command", Message: err.Error()})
			return
		}

		a.streamMu.Lock()
		defer a.streamMu.Unlock()

		a.mu.Lock()
		a.profile = cmd.Profile
		a.controls = cmd.Controls
		a.publishTokenIssuedAt = a.now()
		stepped := a.thermalStepped
		a.mu.Unlock()

		effectiveCmd := cmd
		effectiveCmd.Profile = clampProfileForThermal(cmd.Profile, stepped)
		if stepped && effectiveCmd.Profile != cmd.Profile {
			a.logger.Info("clamped start_stream profile due to active thermal guardrail",
				"desired_preset", cmd.Profile.Preset,
				"active_preset", effectiveCmd.Profile.Preset,
			)
		}
		if err := a.cam.StartStream(ctx, effectiveCmd, a.onCameraStreamState); err != nil {
			a.emitStreamState(protocol.StreamStatusError, err.Error())
		}

	case protocol.TypeStopStream:
		a.streamMu.Lock()
		defer a.streamMu.Unlock()

		a.mu.Lock()
		a.publishTokenIssuedAt = time.Time{}
		a.mu.Unlock()
		prevIdle := a.camIdleSeq.Load()
		a.cam.StopStream()
		if a.camIdleSeq.Load() == prevIdle {
			a.emitStreamState(protocol.StreamStatusIdle, "")
		}

	case protocol.TypeUpdateControls:
		var upd protocol.UpdateControlsCommand
		if err := env.DecodePayload(&upd); err != nil {
			_ = a.sendEnvelope(protocol.TypeError, env.RequestID, protocol.ErrorPayload{Code: "bad_payload", Message: err.Error()})
			return
		}
		if err := upd.Validate(); err != nil {
			_ = a.sendEnvelope(protocol.TypeError, env.RequestID, protocol.ErrorPayload{Code: "invalid_command", Message: err.Error()})
			return
		}

		a.streamMu.Lock()
		defer a.streamMu.Unlock()

		a.mu.Lock()
		a.profile = upd.Profile
		a.controls = upd.Controls
		stepped := a.thermalStepped
		a.mu.Unlock()

		if activeCmd, streaming := a.cam.ActiveCommand(); streaming {
			if a.publishTokenExpired() {
				a.mu.Lock()
				a.publishTokenIssuedAt = time.Time{}
				a.mu.Unlock()
				a.stopStreamSuppressed()
				a.emitStreamState(protocol.StreamStatusIdle, "token_refresh")
				a.logger.Info("requested publish token refresh on live update_controls")
				return
			}
			activeCmd.Profile = clampProfileForThermal(upd.Profile, stepped)
			activeCmd.Controls = upd.Controls
			if stepped && activeCmd.Profile != upd.Profile {
				a.logger.Info("clamped update_controls profile due to active thermal guardrail",
					"desired_preset", upd.Profile.Preset,
					"active_preset", activeCmd.Profile.Preset,
				)
			}
			if err := a.cam.StartStream(ctx, activeCmd, a.onCameraStreamState); err != nil {
				a.emitStreamState(protocol.StreamStatusError, err.Error())
			}
		}
	}
}

func (a *Agent) handleCaptureFrame(ctx context.Context, env protocol.Envelope) {
	var cmd protocol.CaptureFrameCommand
	if err := env.DecodePayload(&cmd); err != nil {
		_ = a.sendEnvelope(protocol.TypeFrameResult, env.RequestID, protocol.FrameResultPayload{
			Status: protocol.FrameResultError,
			Detail: err.Error(),
		})
		return
	}
	if err := cmd.Validate(); err != nil {
		_ = a.sendEnvelope(protocol.TypeFrameResult, env.RequestID, protocol.FrameResultPayload{
			Status: protocol.FrameResultError,
			Detail: err.Error(),
		})
		return
	}
	jpegBytes, err := a.cam.CaptureStill(ctx, cmd.Controls)
	if errors.Is(err, camera.ErrBusyStreaming) {
		_ = a.sendEnvelope(protocol.TypeFrameResult, env.RequestID, protocol.FrameResultPayload{
			Status: protocol.FrameResultBusyStreaming,
			Detail: err.Error(),
		})
		return
	}
	if err != nil {
		_ = a.sendEnvelope(protocol.TypeFrameResult, env.RequestID, protocol.FrameResultPayload{
			Status: protocol.FrameResultError,
			Detail: err.Error(),
		})
		return
	}
	if err := a.uploadFrame(ctx, cmd.UploadToken, jpegBytes); err != nil {
		a.logger.Warn("frame upload failed", "error", err)
		_ = a.sendEnvelope(protocol.TypeFrameResult, env.RequestID, protocol.FrameResultPayload{
			Status: protocol.FrameResultError,
			Detail: err.Error(),
		})
		return
	}
	_ = a.sendEnvelope(protocol.TypeFrameResult, env.RequestID, protocol.FrameResultPayload{Status: protocol.FrameResultUploaded})
}

func (a *Agent) stopStreamSuppressed() {
	a.suppressCamIdle.Store(true)
	defer a.suppressCamIdle.Store(false)
	a.cam.StopStream()
}

func (a *Agent) onCameraStreamState(status protocol.StreamStatus, detail string) {
	if status == protocol.StreamStatusIdle && detail == "" {
		if a.suppressCamIdle.Load() {
			return
		}
		a.camIdleSeq.Add(1)
	}
	a.emitStreamState(status, detail)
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
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (a *Agent) sendEnvelope(msgType protocol.MessageType, requestID string, payload any) error {
	a.mu.Lock()
	conn := a.conn
	baseCtx := a.sessCtx
	a.mu.Unlock()
	return a.sendEnvelopeOn(conn, baseCtx, msgType, requestID, payload)
}

func (a *Agent) sendEnvelopeOn(conn *websocket.Conn, baseCtx context.Context, msgType protocol.MessageType, requestID string, payload any) error {
	if conn == nil {
		return errors.New("not connected")
	}
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	return a.writeEnvelopeLocked(conn, baseCtx, msgType, requestID, payload)
}

func (a *Agent) writeEnvelopeLocked(conn *websocket.Conn, baseCtx context.Context, msgType protocol.MessageType, requestID string, payload any) error {
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if err := baseCtx.Err(); err != nil {
		return err
	}
	env, err := protocol.NewEnvelope(msgType, requestID, payload)
	if err != nil {
		return err
	}
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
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

// controlQueue serializes stream-control commands while coalescing consecutive duplicates.
type controlQueue struct {
	mu     sync.Mutex
	items  []protocol.Envelope
	notify chan struct{}
	closed bool
}

func newControlQueue() *controlQueue {
	return &controlQueue{
		notify: make(chan struct{}, 1),
	}
}

func (q *controlQueue) push(env protocol.Envelope) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	if n := len(q.items); n > 0 && q.items[n-1].Type == env.Type {
		q.items[n-1] = env
	} else {
		if n >= maxControlQueueLen {
			q.items[0] = protocol.Envelope{}
			q.items = q.items[1:]
		}
		q.items = append(q.items, env)
	}
	q.mu.Unlock()

	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *controlQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.items = nil
	q.mu.Unlock()

	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *controlQueue) pop(ctx context.Context) (protocol.Envelope, bool) {
	for {
		q.mu.Lock()
		if q.closed || ctx.Err() != nil {
			q.mu.Unlock()
			return protocol.Envelope{}, false
		}
		if len(q.items) > 0 {
			env := q.items[0]
			q.items[0] = protocol.Envelope{}
			q.items = q.items[1:]
			q.mu.Unlock()
			return env, true
		}
		q.mu.Unlock()

		select {
		case <-ctx.Done():
			return protocol.Envelope{}, false
		case <-q.notify:
		}
	}
}
