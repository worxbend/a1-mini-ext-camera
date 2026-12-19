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
	"log/slog"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/config"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

type reportEnvelope struct {
	Print *protocol.PrinterDelta `json:"print"`
}

// Client is a strictly read-only Bambu Lab A1 mini LAN MQTT subscriber (port 8883 TLS).
// It ONLY subscribes to device/<serial>/report and NEVER publishes control commands.
type Client struct {
	cfg     config.PrinterConfig
	logger  *slog.Logger
	onState func(protocol.PrinterState)

	mu          sync.Mutex
	state       protocol.PrinterState
	lastEmit    time.Time
	lastGCode   string
	lastLayer   int
}

// NewClient constructs a read-only Bambu Lab LAN MQTT subscriber.
func NewClient(cfg config.PrinterConfig, logger *slog.Logger, onState func(protocol.PrinterState)) *Client {
	return &Client{
		cfg:     cfg,
		logger:  logger,
		onState: onState,
	}
}

// Run connects to the local A1 mini broker and streams merged printer state until ctx is cancelled.
func (c *Client) Run(ctx context.Context) {
	if !c.cfg.Enabled {
		return
	}

	topic := fmt.Sprintf("device/%s/report", c.cfg.Serial)
	tlsCfg := buildTLSConfig(c.cfg.TLSSHA256)
	if strings.TrimSpace(c.cfg.TLSSHA256) == "" {
		c.logger.Warn("bambu LAN MQTT running without tls_sha256 cert pin (self-signed LAN TLS)", "host", c.cfg.Host)
	}

	opts := mqtt.NewClientOptions().
		AddBroker(fmt.Sprintf("ssl://%s:%d", c.cfg.Host, c.cfg.Port)).
		SetUsername("bblp").
		SetPassword(c.cfg.AccessCode).
		SetClientID(fmt.Sprintf("a1cam-edge-%d", time.Now().UnixNano()%100000)).
		SetTLSConfig(tlsCfg).
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetConnectRetryInterval(5 * time.Second).
		SetKeepAlive(30 * time.Second)

	opts.OnConnect = func(mc mqtt.Client) {
		c.logger.Info("connected to Bambu A1 mini LAN MQTT (read-only)", "topic", topic)
		tok := mc.Subscribe(topic, 0, func(_ mqtt.Client, msg mqtt.Message) {
			c.HandleReportBytes(msg.Payload(), time.Now().UTC())
		})
		if tok.WaitTimeout(5*time.Second) && tok.Error() != nil {
			c.logger.Warn("bambu MQTT subscribe failed", "topic", topic, "error", tok.Error())
		}
	}
	opts.OnConnectionLost = func(_ mqtt.Client, err error) {
		c.logger.Warn("bambu LAN MQTT connection lost", "error", err)
		c.mu.Lock()
		c.state.Connected = false
		c.state.UpdatedAt = time.Now().UTC()
		snap := c.state
		c.mu.Unlock()
		if c.onState != nil {
			c.onState(snap)
		}
	}

	client := mqtt.NewClient(opts)
	tok := client.Connect()
	for !tok.WaitTimeout(500 * time.Millisecond) {
		if ctx.Err() != nil {
			return
		}
	}
	if err := tok.Error(); err != nil {
		c.logger.Warn("initial bambu MQTT connect returned error (auto-retry active)", "error", err)
	}

	<-ctx.Done()
	client.Disconnect(250)
}

// HandleReportBytes parses a Bambu report payload, merges partial deltas into cached state,
// and emits throttled updates (1 Hz max, immediate on gcode_state or layer transitions).
func (c *Client) HandleReportBytes(payload []byte, now time.Time) bool {
	var env reportEnvelope
	if err := json.Unmarshal(payload, &env); err != nil || env.Print == nil {
		return false
	}

	c.mu.Lock()
	c.state.ApplyDelta(*env.Print, now)
	important := c.state.GCodeState != c.lastGCode || c.state.LayerNum != c.lastLayer
	shouldEmit := important || now.Sub(c.lastEmit) >= time.Second
	var snap protocol.PrinterState
	if shouldEmit {
		c.lastEmit = now
		c.lastGCode = c.state.GCodeState
		c.lastLayer = c.state.LayerNum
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
