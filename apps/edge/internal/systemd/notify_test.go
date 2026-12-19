package systemd

import (
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestNotifySocketDelivery(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "notify.sock")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sockPath, Net: "unixgram"})
	if err != nil {
		t.Fatalf("ListenUnixgram: %v", err)
	}
	defer func() { _ = conn.Close() }()

	t.Setenv("NOTIFY_SOCKET", sockPath)
	t.Setenv("WATCHDOG_USEC", "30000000")

	if got := WatchdogInterval(); got != 15*time.Second {
		t.Fatalf("WatchdogInterval() = %s, want 15s", got)
	}

	if err := Ready(); err != nil {
		t.Fatalf("Ready() failed: %v", err)
	}
	if err := Watchdog(); err != nil {
		t.Fatalf("Watchdog() failed: %v", err)
	}

	buf := make([]byte, 64)
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))

	n, err := conn.Read(buf)
	if err != nil || string(buf[:n]) != "READY=1" {
		t.Fatalf("first msg = %q (err=%v), want READY=1", string(buf[:n]), err)
	}
	n, err = conn.Read(buf)
	if err != nil || string(buf[:n]) != "WATCHDOG=1" {
		t.Fatalf("second msg = %q (err=%v), want WATCHDOG=1", string(buf[:n]), err)
	}
}
