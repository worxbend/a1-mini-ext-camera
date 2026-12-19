package systemd

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// Notify sends a systemd sd_notify payload to $NOTIFY_SOCKET.
// When running outside systemd (NOTIFY_SOCKET unset), it returns nil as a clean no-op.
func Notify(state string) error {
	socketAddr := strings.TrimSpace(os.Getenv("NOTIFY_SOCKET"))
	if socketAddr == "" {
		return nil
	}
	return notifySocket(socketAddr, state)
}

func notifySocket(socketAddr, state string) error {
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: socketAddr, Net: "unixgram"})
	if err != nil {
		return fmt.Errorf("dial notify socket %q: %w", socketAddr, err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.Write([]byte(state)); err != nil {
		return fmt.Errorf("write sd_notify %q: %w", state, err)
	}
	return nil
}

// Ready notifies systemd that the service finished startup (Type=notify).
func Ready() error { return Notify("READY=1") }

// Watchdog resets systemd's WatchdogSec timer.
func Watchdog() error { return Notify("WATCHDOG=1") }

// Stopping notifies systemd that graceful shutdown has started.
func Stopping() error { return Notify("STOPPING=1") }

// WatchdogInterval parses $WATCHDOG_USEC and returns the recommended ping interval (half the timeout).
// Returns 0 when systemd watchdog is disabled.
func WatchdogInterval() time.Duration {
	raw := strings.TrimSpace(os.Getenv("WATCHDOG_USEC"))
	if raw == "" {
		return 0
	}
	usec, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || usec <= 0 {
		return 0
	}
	interval := (time.Duration(usec) * time.Microsecond) / 2
	if interval < time.Second {
		return time.Second
	}
	return interval
}
