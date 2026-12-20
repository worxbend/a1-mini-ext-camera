package bambu

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/config"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

const (
	defaultSubscribeTimeout    = 5 * time.Second
	defaultConnectPollInterval = 500 * time.Millisecond
	defaultReconnectDelay      = 2 * time.Second
)

type reportEnvelope struct {
	Print *protocol.PrinterDelta `json:"print"`
}

// Client is a strictly read-only Bambu Lab A1 mini LAN MQTT subscriber (port 8883 TLS).
// It ONLY subscribes to device/<serial>/report and NEVER publishes control commands.
type Client struct {
	cfg       config.PrinterConfig
	logger    *slog.Logger
	onState   func(protocol.PrinterState)
	serialErr error

	newMQTTClient       func(*mqtt.ClientOptions) mqtt.Client
	subscribeTimeout    time.Duration
	connectPollInterval time.Duration
	reconnectDelay      time.Duration

	// emitMu serializes state transitions and onState delivery across HandleReportBytes
	// and handleConnectionLost. Lock order is strictly acyclic: emitMu -> (onState / agent.writeMu) -> mu.
	emitMu sync.Mutex

	mu            sync.Mutex
	state         protocol.PrinterState
	hasState      bool
	lastEmit      time.Time
	lastGCode     string
	lastLayer     int
	lastSubtask   string
	lastConnected bool
}

// NewClient constructs a read-only Bambu Lab LAN MQTT subscriber.
func NewClient(cfg config.PrinterConfig, logger *slog.Logger, onState func(protocol.PrinterState)) *Client {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	var serialErr error
	if cfg.Enabled {
		serialErr = config.ValidatePrinterSerial(cfg.Serial)
		if serialErr != nil {
			logger.Warn("invalid printer serial for Bambu LAN MQTT", "error", serialErr)
		}
	}
	return &Client{
		cfg:                 cfg,
		logger:              logger,
		onState:             onState,
		serialErr:           serialErr,
		newMQTTClient:       mqtt.NewClient,
		subscribeTimeout:    defaultSubscribeTimeout,
		connectPollInterval: defaultConnectPollInterval,
		reconnectDelay:      defaultReconnectDelay,
	}
}

// Topic validates the configured printer serial and returns the strictly read-only
// Bambu LAN report topic (`device/<serial>/report`).
func (c *Client) Topic() (string, error) {
	if err := config.ValidatePrinterSerial(c.cfg.Serial); err != nil {
		return "", fmt.Errorf("invalid printer serial: %w", err)
	}
	return fmt.Sprintf("device/%s/report", c.cfg.Serial), nil
}

// Snapshot returns the latest known read-only Bambu printer state and whether any
// state has been received or initialized.
func (c *Client) Snapshot() (protocol.PrinterState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.hasState {
		return protocol.PrinterState{}, false
	}
	return c.state, true
}

func formatBrokerURL(host string, port int) string {
	h := strings.TrimSpace(host)
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	return "ssl://" + net.JoinHostPort(h, strconv.Itoa(port))
}

// Run connects to the local A1 mini broker and streams merged printer state until ctx is cancelled.
func (c *Client) Run(ctx context.Context) {
	if !c.cfg.Enabled {
		return
	}
	if c.serialErr != nil {
		c.logger.Error("refusing to start Bambu LAN MQTT with invalid printer serial", "error", c.serialErr)
		return
	}
	topic, err := c.Topic()
	if err != nil {
		c.logger.Error("refusing to start Bambu LAN MQTT with invalid printer serial", "error", err)
		return
	}

	tlsCfg := buildTLSConfig(c.cfg.TLSSHA256)
	if strings.TrimSpace(c.cfg.TLSSHA256) == "" {
		c.logger.Warn("bambu LAN MQTT running without tls_sha256 cert pin (self-signed LAN TLS)", "host", c.cfg.Host)
	}

	subTimeout := c.subscribeTimeout
	if subTimeout <= 0 {
		subTimeout = defaultSubscribeTimeout
	}
	pollInterval := c.connectPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultConnectPollInterval
	}
	reconnectDelay := c.reconnectDelay
	if reconnectDelay <= 0 {
		reconnectDelay = defaultReconnectDelay
	}

	reconnectCh := make(chan struct{}, 1)
	triggerReconnect := func() {
		select {
		case reconnectCh <- struct{}{}:
		default:
		}
	}

	opts := mqtt.NewClientOptions().
		AddBroker(formatBrokerURL(c.cfg.Host, c.cfg.Port)).
		SetUsername("bblp").
		SetPassword(c.cfg.AccessCode).
		SetClientID(fmt.Sprintf("a1cam-edge-%d", time.Now().UnixNano()%100000)).
		SetTLSConfig(tlsCfg).
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetConnectRetryInterval(5 * time.Second).
		SetKeepAlive(30 * time.Second)

	if len(opts.Servers) == 0 {
		c.logger.Error("refusing to start Bambu LAN MQTT with invalid broker URL", "host", c.cfg.Host, "port", c.cfg.Port)
		return
	}

	opts.OnConnect = func(mc mqtt.Client) {
		c.logger.Info("connected to Bambu A1 mini LAN MQTT (read-only)", "topic", topic)
		tok := mc.Subscribe(topic, 0, func(_ mqtt.Client, msg mqtt.Message) {
			c.HandleReportBytes(msg.Payload(), time.Now().UTC())
		})
		if !tok.WaitTimeout(subTimeout) {
			c.logger.Warn("bambu MQTT subscribe timed out; triggering reconnect", "topic", topic, "timeout", subTimeout.String())
			triggerReconnect()
			return
		}
		if err := tok.Error(); err != nil {
			c.logger.Warn("bambu MQTT subscribe failed; triggering reconnect", "topic", topic, "error", err)
			triggerReconnect()
		}
	}
	opts.OnConnectionLost = func(_ mqtt.Client, err error) {
		c.handleConnectionLost(err, time.Now().UTC())
	}

	factory := c.newMQTTClient
	if factory == nil {
		factory = mqtt.NewClient
	}
	client := factory(opts)

	if !c.connectAndWait(ctx, client, pollInterval, reconnectDelay, "initial") {
		return
	}

	for {
		select {
		case <-ctx.Done():
			client.Disconnect(250)
			return
		case <-reconnectCh:
			if ctx.Err() != nil {
				client.Disconnect(250)
				return
			}
			client.Disconnect(250)
			timer := time.NewTimer(reconnectDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if !c.connectAndWait(ctx, client, pollInterval, reconnectDelay, "subscribe-retry") {
				return
			}
		}
	}
}

func (c *Client) connectAndWait(ctx context.Context, client mqtt.Client, pollInterval, reconnectDelay time.Duration, phase string) bool {
	for {
		if ctx.Err() != nil {
			return false
		}
		tok := client.Connect()
		for !tok.WaitTimeout(pollInterval) {
			if ctx.Err() != nil {
				client.Disconnect(250)
				return false
			}
		}
		if ctx.Err() != nil {
			client.Disconnect(250)
			return false
		}
		err := tok.Error()
		if err == nil {
			return true
		}
		c.logger.Warn("bambu MQTT connect failed; retrying", "phase", phase, "error", err, "retry_in", reconnectDelay.String())
		timer := time.NewTimer(reconnectDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

func (c *Client) handleConnectionLost(err error, now time.Time) {
	c.logger.Warn("bambu LAN MQTT connection lost", "error", err)

	c.emitMu.Lock()
	defer c.emitMu.Unlock()

	c.mu.Lock()
	c.state = protocol.PrinterState{
		Connected: false,
		UpdatedAt: now.UTC(),
	}
	c.hasState = true
	c.lastEmit = time.Time{}
	c.lastGCode = ""
	c.lastLayer = 0
	c.lastSubtask = ""
	c.lastConnected = false
	snap := c.state
	c.mu.Unlock()

	if c.onState != nil {
		c.onState(snap)
	}
}

// HandleReportBytes parses a Bambu report payload, merges partial deltas into cached state,
// and emits throttled updates (1 Hz max, immediate on Connected, gcode_state, subtask_name,
// or layer transitions).
func (c *Client) HandleReportBytes(payload []byte, now time.Time) bool {
	var env reportEnvelope
	if err := json.Unmarshal(payload, &env); err != nil || env.Print == nil {
		return false
	}

	c.emitMu.Lock()
	defer c.emitMu.Unlock()

	c.mu.Lock()
	prevConnected := c.state.Connected
	c.state.ApplyDelta(*env.Print, now)
	c.hasState = true
	reconnected := (!prevConnected && c.state.Connected) || (!c.lastConnected && c.state.Connected)
	important := reconnected ||
		c.state.GCodeState != c.lastGCode ||
		c.state.LayerNum != c.lastLayer ||
		c.state.SubtaskName != c.lastSubtask
	shouldEmit := important || c.lastEmit.IsZero() || now.Sub(c.lastEmit) >= time.Second
	var snap protocol.PrinterState
	if shouldEmit {
		c.lastEmit = now
		c.lastGCode = c.state.GCodeState
		c.lastLayer = c.state.LayerNum
		c.lastSubtask = c.state.SubtaskName
		c.lastConnected = c.state.Connected
		snap = c.state
	}
	c.mu.Unlock()

	if shouldEmit && c.onState != nil {
		c.onState(snap)
	}
	return shouldEmit
}

func buildTLSConfig(expectedSHA256 string) *tls.Config {
	pin := strings.ToLower(strings.TrimSpace(expectedSHA256))
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, // Bambu LAN certs do not include LAN IP SANs; optional pin checked below.
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			return VerifyLeafCertSHA256(rawCerts, pin)
		},
	}
}

// VerifyLeafCertSHA256 validates a DER leaf certificate against an expected 64-char hex SHA-256 fingerprint.
func VerifyLeafCertSHA256(rawCerts [][]byte, expectedHex string) error {
	pin := strings.ToLower(strings.TrimSpace(expectedHex))
	if pin == "" {
		return nil
	}
	if len(rawCerts) == 0 {
		return errors.New("no peer certificate presented")
	}
	sum := sha256.Sum256(rawCerts[0])
	actual := hex.EncodeToString(sum[:])
	if actual != pin {
		return fmt.Errorf("printer TLS certificate fingerprint mismatch: got %s, want %s", actual, pin)
	}
	return nil
}
