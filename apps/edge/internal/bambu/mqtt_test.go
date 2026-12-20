package bambu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/config"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

type fakeToken struct {
	done chan struct{}
	err  error
}

func newDoneToken(err error) *fakeToken {
	ch := make(chan struct{})
	close(ch)
	return &fakeToken{done: ch, err: err}
}

func newPendingToken() *fakeToken {
	return &fakeToken{done: make(chan struct{})}
}

func (f *fakeToken) Wait() bool {
	<-f.done
	return true
}

func (f *fakeToken) WaitTimeout(d time.Duration) bool {
	select {
	case <-f.done:
		return true
	case <-time.After(d):
		return false
	}
}

func (f *fakeToken) Done() <-chan struct{} { return f.done }
func (f *fakeToken) Error() error          { return f.err }

type fakeMessage struct {
	topic   string
	payload []byte
}

func (m fakeMessage) Duplicate() bool   { return false }
func (m fakeMessage) Qos() byte         { return 0 }
func (m fakeMessage) Retained() bool    { return false }
func (m fakeMessage) Topic() string     { return m.topic }
func (m fakeMessage) MessageID() uint16 { return 1 }
func (m fakeMessage) Payload() []byte   { return m.payload }
func (m fakeMessage) Ack()              {}

type fakeMQTTClient struct {
	opts *mqtt.ClientOptions

	mu                sync.Mutex
	subscribedTopics  []string
	handlers          map[string]mqtt.MessageHandler
	publishCalls      int
	connectCalls      int
	disconnectCalls   int
	lastDisconnectMs  uint
	connectHook       func(call int, c *fakeMQTTClient) mqtt.Token
	subscribeHook     func(call int, topic string, cb mqtt.MessageHandler) mqtt.Token
	subscribeCallCnt  int
	connected         atomic.Bool
}

func newFakeMQTTClient(opts *mqtt.ClientOptions) *fakeMQTTClient {
	return &fakeMQTTClient{
		opts:     opts,
		handlers: make(map[string]mqtt.MessageHandler),
	}
}

func (f *fakeMQTTClient) IsConnected() bool      { return f.connected.Load() }
func (f *fakeMQTTClient) IsConnectionOpen() bool { return f.connected.Load() }

func (f *fakeMQTTClient) Connect() mqtt.Token {
	f.mu.Lock()
	f.connectCalls++
	call := f.connectCalls
	hook := f.connectHook
	f.mu.Unlock()
	if hook != nil {
		return hook(call, f)
	}
	f.connected.Store(true)
	if f.opts.OnConnect != nil {
		go f.opts.OnConnect(f)
	}
	return newDoneToken(nil)
}

func (f *fakeMQTTClient) Disconnect(quiesce uint) {
	f.connected.Store(false)
	f.mu.Lock()
	f.disconnectCalls++
	f.lastDisconnectMs = quiesce
	f.mu.Unlock()
}

func (f *fakeMQTTClient) Publish(string, byte, bool, interface{}) mqtt.Token {
	f.mu.Lock()
	f.publishCalls++
	f.mu.Unlock()
	return newDoneToken(errors.New("publish forbidden in read-only client"))
}

func (f *fakeMQTTClient) Subscribe(topic string, _ byte, callback mqtt.MessageHandler) mqtt.Token {
	f.mu.Lock()
	f.subscribeCallCnt++
	call := f.subscribeCallCnt
	f.subscribedTopics = append(f.subscribedTopics, topic)
	f.handlers[topic] = callback
	hook := f.subscribeHook
	f.mu.Unlock()
	if hook != nil {
		return hook(call, topic, callback)
	}
	return newDoneToken(nil)
}

func (f *fakeMQTTClient) SubscribeMultiple(map[string]byte, mqtt.MessageHandler) mqtt.Token {
	return newDoneToken(nil)
}
func (f *fakeMQTTClient) Unsubscribe(...string) mqtt.Token        { return newDoneToken(nil) }
func (f *fakeMQTTClient) AddRoute(string, mqtt.MessageHandler)    {}
func (f *fakeMQTTClient) DeleteRoute(string)                      {}
func (f *fakeMQTTClient) OptionsReader() mqtt.ClientOptionsReader { return mqtt.ClientOptionsReader{} }

func TestHandleReportBytesMergesPartialDeltasAndThrottles(t *testing.T) {
	t.Parallel()

	var emitted []protocol.PrinterState
	client := NewClient(config.PrinterConfig{Enabled: true, Serial: "0309DA000000001"}, slog.New(slog.NewTextHandler(io.Discard, nil)), func(st protocol.PrinterState) {
		emitted = append(emitted, st)
	})

	t0 := time.Date(2026, time.December, 20, 2, 0, 0, 0, time.UTC)
	if !client.HandleReportBytes([]byte(`{"print":{"gcode_state":"RUNNING","subtask_name":"case.3mf","layer_num":1,"total_layer_num":100,"nozzle_temper":215.2,"bed_temper":60.0}}`), t0) {
		t.Fatal("expected initial report to emit")
	}

	// Temperature-only tick 200ms later should be throttled
	if client.HandleReportBytes([]byte(`{"print":{"nozzle_temper":216.0}}`), t0.Add(200*time.Millisecond)) {
		t.Fatal("expected non-transition delta within 1s to be throttled")
	}

	// Layer advance 300ms later MUST emit immediately and preserve subtask_name + updated nozzle temp
	if !client.HandleReportBytes([]byte(`{"print":{"layer_num":2}}`), t0.Add(300*time.Millisecond)) {
		t.Fatal("expected layer transition to emit immediately")
	}

	if len(emitted) != 2 {
		t.Fatalf("emitted count = %d, want 2", len(emitted))
	}
	last := emitted[1]
	if last.SubtaskName != "case.3mf" || last.LayerNum != 2 || last.NozzleTempC != 216.0 || last.BedTempC != 60.0 {
		t.Fatalf("unexpected merged state: %+v", last)
	}
}

func TestCrossPrintStateResetAndSubtaskImmediateEmit(t *testing.T) {
	t.Parallel()

	var emitted []protocol.PrinterState
	client := NewClient(config.PrinterConfig{Enabled: true, Serial: "0309DA000000001"}, slog.New(slog.NewTextHandler(io.Discard, nil)), func(st protocol.PrinterState) {
		emitted = append(emitted, st)
	})

	t0 := time.Date(2026, time.December, 20, 3, 0, 0, 0, time.UTC)
	client.HandleReportBytes([]byte(`{"print":{"gcode_state":"RUNNING","subtask_name":"first_job.3mf","layer_num":85,"total_layer_num":85,"mc_percent":100}}`), t0)
	client.HandleReportBytes([]byte(`{"print":{"gcode_state":"FINISH"}}`), t0.Add(200*time.Millisecond))

	// Starting a new print must clear old layer/progress/subtask before applying new fields.
	if !client.HandleReportBytes([]byte(`{"print":{"gcode_state":"PREPARE"}}`), t0.Add(400*time.Millisecond)) {
		t.Fatal("expected gcode_state transition to PREPARE to emit immediately")
	}
	prep := emitted[len(emitted)-1]
	if prep.LayerNum != 0 || prep.TotalLayerNum != 0 || prep.ProgressPct != 0 || prep.SubtaskName != "" {
		t.Fatalf("expected stale print state cleared on new print, got %+v", prep)
	}

	// SubtaskName change within 1s (with same gcode_state and layer_num=0) MUST emit immediately.
	if !client.HandleReportBytes([]byte(`{"print":{"subtask_name":"second_job.3mf"}}`), t0.Add(500*time.Millisecond)) {
		t.Fatal("expected SubtaskName transition to emit immediately")
	}
	if got := emitted[len(emitted)-1].SubtaskName; got != "second_job.3mf" {
		t.Fatalf("SubtaskName = %q, want second_job.3mf", got)
	}
}

func TestDisconnectClearsStaleStateAndReconnectEmitsConnectedImmediately(t *testing.T) {
	t.Parallel()

	var emitted []protocol.PrinterState
	client := NewClient(config.PrinterConfig{Enabled: true, Serial: "0309DA000000001"}, slog.New(slog.NewTextHandler(io.Discard, nil)), func(st protocol.PrinterState) {
		emitted = append(emitted, st)
	})

	t0 := time.Date(2026, time.December, 20, 3, 10, 0, 0, time.UTC)
	client.HandleReportBytes([]byte(`{"print":{"gcode_state":"RUNNING","subtask_name":"benchy.3mf","layer_num":42,"total_layer_num":100,"mc_percent":42}}`), t0)

	// Connection drops: must clear stale print job fields and emit Connected=false.
	client.handleConnectionLost(errors.New("eof"), t0.Add(100*time.Millisecond))
	disc := emitted[len(emitted)-1]
	if disc.Connected || disc.GCodeState != "" || disc.SubtaskName != "" || disc.LayerNum != 0 || disc.ProgressPct != 0 {
		t.Fatalf("expected clean disconnected state without stale job fields, got %+v", disc)
	}

	// Temperature-only report 150ms later after reconnect MUST emit immediately with Connected=true.
	if !client.HandleReportBytes([]byte(`{"print":{"nozzle_temper":210.5}}`), t0.Add(250*time.Millisecond)) {
		t.Fatal("expected Connected false->true transition to emit immediately")
	}
	reconn := emitted[len(emitted)-1]
	if !reconn.Connected || reconn.NozzleTempC != 210.5 || reconn.SubtaskName != "" || reconn.LayerNum != 0 {
		t.Fatalf("unexpected reconnected state: %+v", reconn)
	}
}

func TestMalformedAndNonPrintPayloadsIgnored(t *testing.T) {
	t.Parallel()

	emits := 0
	client := NewClient(config.PrinterConfig{Enabled: true, Serial: "0309DA000000001"}, slog.New(slog.NewTextHandler(io.Discard, nil)), func(protocol.PrinterState) {
		emits++
	})

	t0 := time.Now().UTC()
	for _, payload := range []string{
		"",
		"not-json",
		"{}",
		`{"system":{"command":"get_version"}}`,
		`{"print":null}`,
	} {
		if client.HandleReportBytes([]byte(payload), t0) {
			t.Fatalf("expected payload %q to be ignored", payload)
		}
	}
	if emits != 0 {
		t.Fatalf("expected 0 emissions for malformed/non-print payloads, got %d", emits)
	}
}

func TestVerifyLeafCertSHA256EdgeCases(t *testing.T) {
	t.Parallel()

	raw := []byte("fake-der-certificate-bytes")
	sum := sha256.Sum256(raw)
	goodLower := hex.EncodeToString(sum[:])
	goodUpper := strings.ToUpper(goodLower)

	if err := VerifyLeafCertSHA256([][]byte{raw}, goodLower); err != nil {
		t.Fatalf("expected lowercase matching fingerprint to pass: %v", err)
	}
	if err := VerifyLeafCertSHA256([][]byte{raw}, "  "+goodUpper+"\n"); err != nil {
		t.Fatalf("expected uppercase matching fingerprint with whitespace to pass: %v", err)
	}
	if err := VerifyLeafCertSHA256(nil, ""); err != nil {
		t.Fatalf("expected empty pin to pass without peer certs: %v", err)
	}
	if err := VerifyLeafCertSHA256(nil, "   "); err != nil {
		t.Fatalf("expected whitespace pin to pass without peer certs: %v", err)
	}
	if err := VerifyLeafCertSHA256(nil, goodLower); err == nil {
		t.Fatal("expected missing peer cert with non-empty pin to fail")
	}
	if err := VerifyLeafCertSHA256([][]byte{raw}, "0000000000000000000000000000000000000000000000000000000000000000"); err == nil {
		t.Fatal("expected mismatched fingerprint to fail")
	}
}

func TestInvalidSerialRejectedByConfigAndClient(t *testing.T) {
	t.Parallel()

	invalidSerials := []string{
		"",
		"0309+123",
		"0309#123",
		"0309/request",
		"0309 123",
		" 0309DA000000001",
		"0309DA000000001\n",
		"0309\tDA000000001",
	}

	for _, serial := range invalidSerials {
		if err := config.ValidatePrinterSerial(serial); err == nil {
			t.Fatalf("ValidatePrinterSerial(%q) = nil, want error", serial)
		}

		cfg := config.Default()
		cfg.Backend.URL = "https://cam.example.com"
		cfg.Backend.Token = "a1cam_test"
		cfg.Printer.Enabled = true
		cfg.Printer.Host = "192.168.1.50"
		cfg.Printer.Serial = serial
		cfg.Printer.AccessCode = "12345678"
		if err := cfg.Validate(); err == nil {
			t.Fatalf("Config.Validate() accepted invalid printer serial %q", serial)
		}

		factoryCalled := false
		client := NewClient(cfg.Printer, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
		client.newMQTTClient = func(opts *mqtt.ClientOptions) mqtt.Client {
			factoryCalled = true
			return newFakeMQTTClient(opts)
		}
		if _, err := client.Topic(); err == nil {
			t.Fatalf("Client.Topic() accepted invalid serial %q", serial)
		}
		client.Run(context.Background())
		if factoryCalled {
			t.Fatalf("Client.Run() should not dial MQTT broker for invalid serial %q", serial)
		}
	}
}

func TestReadOnlyMQTTSubscribeTopicZeroPublishesAndSubscribeTimeoutRetry(t *testing.T) {
	t.Parallel()

	var stateMu sync.Mutex
	var states []protocol.PrinterState
	gotState := make(chan struct{}, 4)

	cfg := config.PrinterConfig{
		Enabled:    true,
		Host:       "192.168.1.50",
		Port:       8883,
		Serial:     "0309DA000000001",
		AccessCode: "12345678",
	}

	var fake *fakeMQTTClient
	subSucceeded := make(chan struct{}, 1)

	client := NewClient(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), func(st protocol.PrinterState) {
		stateMu.Lock()
		states = append(states, st)
		stateMu.Unlock()
		select {
		case gotState <- struct{}{}:
		default:
		}
	})
	client.subscribeTimeout = 40 * time.Millisecond
	client.connectPollInterval = 10 * time.Millisecond
	client.reconnectDelay = 20 * time.Millisecond
	client.newMQTTClient = func(opts *mqtt.ClientOptions) mqtt.Client {
		fake = newFakeMQTTClient(opts)
		fake.subscribeHook = func(call int, topic string, cb mqtt.MessageHandler) mqtt.Token {
			if call == 1 {
				// First subscribe hangs past subscribeTimeout -> must trigger reconnect!
				return newPendingToken()
			}
			select {
			case subSucceeded <- struct{}{}:
			default:
			}
			go cb(fake, fakeMessage{
				topic:   topic,
				payload: []byte(`{"print":{"gcode_state":"RUNNING","subtask_name":"plate1.3mf","layer_num":3}}`),
			})
			return newDoneToken(nil)
		}
		return fake
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Run(ctx)
	}()

	select {
	case <-subSucceeded:
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for subscribe retry after timeout")
	}

	select {
	case <-gotState:
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for printer state emission")
	}

	cancel()
	<-done

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if fake.publishCalls != 0 {
		t.Fatalf("read-only invariant violated: Publish called %d times", fake.publishCalls)
	}
	if len(fake.subscribedTopics) < 2 {
		t.Fatalf("expected subscribe retry (at least 2 attempts), got %v", fake.subscribedTopics)
	}
	for _, topic := range fake.subscribedTopics {
		if topic != "device/0309DA000000001/report" {
			t.Fatalf("unexpected subscribed topic %q, want strictly device/0309DA000000001/report", topic)
		}
	}
	if fake.disconnectCalls < 2 {
		t.Fatalf("expected Disconnect called on subscribe timeout reconnect and shutdown, got %d", fake.disconnectCalls)
	}

	stateMu.Lock()
	defer stateMu.Unlock()
	if len(states) == 0 || states[0].SubtaskName != "plate1.3mf" || states[0].LayerNum != 3 {
		t.Fatalf("unexpected emitted printer states: %+v", states)
	}
}

func TestContextCancellationDuringConnectCallsDisconnect(t *testing.T) {
	t.Parallel()

	cfg := config.PrinterConfig{
		Enabled:    true,
		Host:       "192.168.1.50",
		Port:       8883,
		Serial:     "0309DA000000001",
		AccessCode: "12345678",
	}

	var fake *fakeMQTTClient
	connectStarted := make(chan struct{}, 1)

	client := NewClient(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	client.connectPollInterval = 15 * time.Millisecond
	client.newMQTTClient = func(opts *mqtt.ClientOptions) mqtt.Client {
		fake = newFakeMQTTClient(opts)
		fake.connectHook = func(_ int, _ *fakeMQTTClient) mqtt.Token {
			select {
			case connectStarted <- struct{}{}:
			default:
			}
			// Simulate Paho SetConnectRetry blocking indefinitely while broker is unreachable.
			return newPendingToken()
		}
		return fake
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Run(ctx)
	}()

	select {
	case <-connectStarted:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for Connect()")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Client.Run did not exit promptly when ctx cancelled during Connect()")
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.disconnectCalls != 1 || fake.lastDisconnectMs != 250 {
		t.Fatalf("expected Disconnect(250) on ctx cancel during Connect(), got calls=%d ms=%d", fake.disconnectCalls, fake.lastDisconnectMs)
	}
	if fake.publishCalls != 0 {
		t.Fatalf("expected 0 Publish calls, got %d", fake.publishCalls)
	}
}

func TestBrokerURLFormattingIPv6AndTrimmedHost(t *testing.T) {
	t.Parallel()

	cases := []struct {
		host string
		port int
		want string
	}{
		{"192.168.1.50", 8883, "ssl://192.168.1.50:8883"},
		{"  192.168.1.50 \t", 8883, "ssl://192.168.1.50:8883"},
		{"::1", 8883, "ssl://[::1]:8883"},
		{" fd00::50 ", 8883, "ssl://[fd00::50]:8883"},
		{"[::1]", 8883, "ssl://[::1]:8883"},
		{"printer.lan", 8883, "ssl://printer.lan:8883"},
	}
	for _, tc := range cases {
		if got := formatBrokerURL(tc.host, tc.port); got != tc.want {
			t.Fatalf("formatBrokerURL(%q, %d) = %q, want %q", tc.host, tc.port, got, tc.want)
		}
	}

	// Verify Client.Run wires the formatted IPv6 broker URL into paho ClientOptions.
	cfg := config.PrinterConfig{
		Enabled:    true,
		Host:       "  fd00::50  ",
		Port:       8883,
		Serial:     "0309DA000000001",
		AccessCode: "12345678",
	}
	brokerSeen := make(chan string, 1)
	client := NewClient(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	client.newMQTTClient = func(opts *mqtt.ClientOptions) mqtt.Client {
		if len(opts.Servers) > 0 {
			brokerSeen <- opts.Servers[0].String()
		}
		return newFakeMQTTClient(opts)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Run(ctx)
	}()

	select {
	case got := <-brokerSeen:
		if got != "ssl://[fd00::50]:8883" {
			cancel()
			<-done
			t.Fatalf("paho broker URL = %q, want ssl://[fd00::50]:8883", got)
		}
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for MQTT client creation")
	}
	cancel()
	<-done
}

func TestSnapshotConcurrencyAndLifecycle(t *testing.T) {
	t.Parallel()

	client := NewClient(config.PrinterConfig{Enabled: true, Serial: "0309DA000000001"}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	if _, ok := client.Snapshot(); ok {
		t.Fatal("expected Snapshot() ok == false before any state received")
	}

	t0 := time.Date(2026, time.December, 20, 4, 0, 0, 0, time.UTC)
	client.HandleReportBytes([]byte(`{"print":{"gcode_state":"RUNNING","subtask_name":"part.3mf","layer_num":7,"nozzle_temper":215.0}}`), t0)

	snap, ok := client.Snapshot()
	if !ok || !snap.Connected || snap.SubtaskName != "part.3mf" || snap.LayerNum != 7 {
		t.Fatalf("unexpected initial Snapshot: ok=%v snap=%+v", ok, snap)
	}

	// Concurrent reads and writes under -race.
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := range 100 {
			client.HandleReportBytes([]byte(`{"print":{"nozzle_temper":218.5}}`), t0.Add(time.Duration(i)*10*time.Millisecond))
		}
	}()
	go func() {
		defer wg.Done()
		for i := range 20 {
			client.handleConnectionLost(errors.New("drop"), t0.Add(time.Duration(i)*50*time.Millisecond))
		}
	}()
	go func() {
		defer wg.Done()
		for range 100 {
			_, _ = client.Snapshot()
		}
	}()
	wg.Wait()

	// Even after disconnect, Snapshot reports known state (Connected=false, ok=true).
	client.handleConnectionLost(errors.New("final drop"), t0.Add(10*time.Second))
	snap, ok = client.Snapshot()
	if !ok || snap.Connected {
		t.Fatalf("expected disconnected Snapshot (ok=true, Connected=false), got ok=%v snap=%+v", ok, snap)
	}
}

func TestSubscribeErrorTriggersReconnectWithoutPublishing(t *testing.T) {
	t.Parallel()

	cfg := config.PrinterConfig{
		Enabled:    true,
		Host:       "192.168.1.50",
		Port:       8883,
		Serial:     "0309DA000000001",
		AccessCode: "12345678",
	}

	var fake *fakeMQTTClient
	subSucceeded := make(chan struct{}, 1)

	client := NewClient(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	client.subscribeTimeout = 200 * time.Millisecond
	client.connectPollInterval = 10 * time.Millisecond
	client.reconnectDelay = 20 * time.Millisecond
	client.newMQTTClient = func(opts *mqtt.ClientOptions) mqtt.Client {
		fake = newFakeMQTTClient(opts)
		fake.subscribeHook = func(call int, _ string, _ mqtt.MessageHandler) mqtt.Token {
			if call == 1 {
				return newDoneToken(errors.New("suback denied"))
			}
			select {
			case subSucceeded <- struct{}{}:
			default:
			}
			return newDoneToken(nil)
		}
		return fake
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Run(ctx)
	}()

	select {
	case <-subSucceeded:
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for reconnect after subscribe tok.Error()")
	}

	cancel()
	<-done

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.publishCalls != 0 {
		t.Fatalf("read-only invariant violated: Publish called %d times", fake.publishCalls)
	}
	if len(fake.subscribedTopics) < 2 {
		t.Fatalf("expected >= 2 subscribe attempts after tok.Error(), got %v", fake.subscribedTopics)
	}
	if fake.disconnectCalls < 2 {
		t.Fatalf("expected Disconnect called for reconnect and shutdown, got %d", fake.disconnectCalls)
	}
}

func TestBuildTLSConfigWiresCertificatePinVerification(t *testing.T) {
	t.Parallel()

	rawCert := []byte("bambu-lan-leaf-cert-der")
	sum := sha256.Sum256(rawCert)
	pin := hex.EncodeToString(sum[:])

	tlsPinned := buildTLSConfig("  " + strings.ToUpper(pin) + "  ")
	if tlsPinned.VerifyPeerCertificate == nil {
		t.Fatal("expected VerifyPeerCertificate callback to be configured")
	}
	if err := tlsPinned.VerifyPeerCertificate([][]byte{rawCert}, nil); err != nil {
		t.Fatalf("expected matching pinned cert to pass VerifyPeerCertificate: %v", err)
	}
	if err := tlsPinned.VerifyPeerCertificate([][]byte{[]byte("wrong-cert")}, nil); err == nil {
		t.Fatal("expected mismatched cert to fail VerifyPeerCertificate")
	}
	if err := tlsPinned.VerifyPeerCertificate(nil, nil); err == nil {
		t.Fatal("expected empty peer certs to fail VerifyPeerCertificate when pinned")
	}

	tlsUnpinned := buildTLSConfig("")
	if err := tlsUnpinned.VerifyPeerCertificate([][]byte{[]byte("any-self-signed-cert")}, nil); err != nil {
		t.Fatalf("expected unpinned TLS config to allow self-signed LAN cert, got %v", err)
	}
}

func TestPartialDeltasBeforeFirstGCodeStatePreservedOnStartupAndReconnect(t *testing.T) {
	t.Parallel()

	for _, firstGCode := range []string{"RUNNING", "PREPARE"} {
		t.Run("startup_"+firstGCode, func(t *testing.T) {
			t.Parallel()

			var emitted []protocol.PrinterState
			client := NewClient(config.PrinterConfig{Enabled: true, Serial: "0309DA000000001"}, slog.New(slog.NewTextHandler(io.Discard, nil)), func(st protocol.PrinterState) {
				emitted = append(emitted, st)
			})

			t0 := time.Date(2026, time.December, 20, 10, 0, 0, 0, time.UTC)
			// Partial deltas arrive before any gcode_state (strictly read-only MQTT, no pushall).
			if !client.HandleReportBytes([]byte(`{"print":{"subtask_name":"benchy.3mf","layer_num":14,"total_layer_num":120}}`), t0) {
				t.Fatal("expected initial partial delta to emit")
			}
			client.HandleReportBytes([]byte(`{"print":{"mc_percent":25,"mc_remaining_time":42,"nozzle_temper":215.5,"bed_temper":60.0}}`), t0.Add(200*time.Millisecond))

			// First gcode_state packet arrives -> must preserve all prior partial delta fields.
			if !client.HandleReportBytes([]byte(`{"print":{"gcode_state":"`+firstGCode+`"}}`), t0.Add(400*time.Millisecond)) {
				t.Fatalf("expected first gcode_state %s to emit immediately", firstGCode)
			}

			got := emitted[len(emitted)-1]
			if !got.Connected || got.GCodeState != firstGCode || got.SubtaskName != "benchy.3mf" ||
				got.LayerNum != 14 || got.TotalLayerNum != 120 || got.ProgressPct != 25 ||
				got.RemainingMin != 42 || got.NozzleTempC != 215.5 || got.BedTempC != 60.0 {
				t.Fatalf("partial deltas before initial %s were not preserved: %+v", firstGCode, got)
			}
		})

		t.Run("after_disconnect_"+firstGCode, func(t *testing.T) {
			t.Parallel()

			var emitted []protocol.PrinterState
			client := NewClient(config.PrinterConfig{Enabled: true, Serial: "0309DA000000001"}, slog.New(slog.NewTextHandler(io.Discard, nil)), func(st protocol.PrinterState) {
				emitted = append(emitted, st)
			})

			t0 := time.Date(2026, time.December, 20, 10, 5, 0, 0, time.UTC)
			client.HandleReportBytes([]byte(`{"print":{"gcode_state":"RUNNING","subtask_name":"old_job.3mf","layer_num":99,"total_layer_num":100,"mc_percent":99}}`), t0)

			// Connection drops -> clears stale state and gcode_state.
			client.handleConnectionLost(errors.New("broker reset"), t0.Add(100*time.Millisecond))

			// After reconnect, partial deltas arrive BEFORE the first gcode_state packet.
			if !client.HandleReportBytes([]byte(`{"print":{"subtask_name":"new_job.3mf","layer_num":7,"total_layer_num":80}}`), t0.Add(200*time.Millisecond)) {
				t.Fatal("expected first post-reconnect delta to emit immediately")
			}
			client.HandleReportBytes([]byte(`{"print":{"mc_percent":12,"mc_remaining_time":55,"nozzle_temper":218.0,"bed_temper":62.0}}`), t0.Add(300*time.Millisecond))

			// First post-reconnect gcode_state arrives -> must NOT wipe the partial deltas.
			if !client.HandleReportBytes([]byte(`{"print":{"gcode_state":"`+firstGCode+`"}}`), t0.Add(400*time.Millisecond)) {
				t.Fatalf("expected post-reconnect gcode_state %s to emit immediately", firstGCode)
			}

			got := emitted[len(emitted)-1]
			if !got.Connected || got.GCodeState != firstGCode || got.SubtaskName != "new_job.3mf" ||
				got.LayerNum != 7 || got.TotalLayerNum != 80 || got.ProgressPct != 12 ||
				got.RemainingMin != 55 || got.NozzleTempC != 218.0 || got.BedTempC != 62.0 {
				t.Fatalf("partial deltas after disconnect before %s were not preserved: %+v", firstGCode, got)
			}
		})
	}
}

func TestReadOnlyMQTTClientPreservesPreGCodeDeltasWithZeroPublishes(t *testing.T) {
	t.Parallel()

	cfg := config.PrinterConfig{
		Enabled:    true,
		Host:       "192.168.1.50",
		Port:       8883,
		Serial:     "0309DA000000001",
		AccessCode: "12345678",
	}

	gotRunning := make(chan protocol.PrinterState, 1)
	var fake *fakeMQTTClient

	client := NewClient(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), func(st protocol.PrinterState) {
		if st.GCodeState == "RUNNING" {
			select {
			case gotRunning <- st:
			default:
			}
		}
	})
	client.newMQTTClient = func(opts *mqtt.ClientOptions) mqtt.Client {
		fake = newFakeMQTTClient(opts)
		fake.subscribeHook = func(_ int, topic string, cb mqtt.MessageHandler) mqtt.Token {
			go func() {
				cb(fake, fakeMessage{
					topic:   topic,
					payload: []byte(`{"print":{"subtask_name":"readonly_plate.3mf","layer_num":5,"total_layer_num":50,"mc_percent":10}}`),
				})
				cb(fake, fakeMessage{
					topic:   topic,
					payload: []byte(`{"print":{"gcode_state":"RUNNING"}}`),
				})
			}()
			return newDoneToken(nil)
		}
		return fake
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Run(ctx)
	}()

	var st protocol.PrinterState
	select {
	case st = <-gotRunning:
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for RUNNING state")
	}

	cancel()
	<-done

	fake.mu.Lock()
	publishes := fake.publishCalls
	fake.mu.Unlock()
	if publishes != 0 {
		t.Fatalf("read-only MQTT invariant violated: Publish called %d times (must never publish pushall)", publishes)
	}
	if !st.Connected || st.SubtaskName != "readonly_plate.3mf" || st.LayerNum != 5 || st.TotalLayerNum != 50 || st.ProgressPct != 10 {
		t.Fatalf("pre-gcode partial deltas lost in read-only Run flow: %+v", st)
	}
}
