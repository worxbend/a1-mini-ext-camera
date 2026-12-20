package systemd

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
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
	if err := Stopping(); err != nil {
		t.Fatalf("Stopping() failed: %v", err)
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
	n, err = conn.Read(buf)
	if err != nil || string(buf[:n]) != "STOPPING=1" {
		t.Fatalf("third msg = %q (err=%v), want STOPPING=1", string(buf[:n]), err)
	}
}

func TestWatchdogIntervalPIDAndSmallUsec(t *testing.T) {
	t.Setenv("WATCHDOG_USEC", "30000000")

	// Matching WATCHDOG_PID enables watchdog.
	t.Setenv("WATCHDOG_PID", strconv.Itoa(os.Getpid()))
	if got := WatchdogInterval(); got != 15*time.Second {
		t.Fatalf("WatchdogInterval() with matching PID = %s, want 15s", got)
	}

	// Mismatched WATCHDOG_PID disables watchdog per sd_watchdog_enabled(3).
	t.Setenv("WATCHDOG_PID", strconv.Itoa(os.Getpid()+1))
	if got := WatchdogInterval(); got != 0 {
		t.Fatalf("WatchdogInterval() with mismatched PID = %s, want 0", got)
	}

	// Malformed WATCHDOG_PID disables watchdog.
	t.Setenv("WATCHDOG_PID", "not-a-pid")
	if got := WatchdogInterval(); got != 0 {
		t.Fatalf("WatchdogInterval() with invalid PID = %s, want 0", got)
	}

	// Clear WATCHDOG_PID and test small/edge WATCHDOG_USEC values.
	t.Setenv("WATCHDOG_PID", "")
	cases := []struct {
		usec string
		want time.Duration
	}{
		{"0", 0},
		{"-100", 0},
		{"", 0},
		{"1000000", 500 * time.Millisecond}, // 1s timeout -> 500ms ping (half)
		{"200000", 100 * time.Millisecond},  // 200ms timeout -> 100ms ping (floor == half)
		{"100000", 50 * time.Millisecond},   // 100ms timeout -> 50ms ping (never exceeds half!)
		{"10000", 5 * time.Millisecond},     // 10ms timeout -> 5ms ping (never exceeds half!)
	}
	for _, tc := range cases {
		t.Setenv("WATCHDOG_USEC", tc.usec)
		got := WatchdogInterval()
		if got != tc.want {
			t.Fatalf("WatchdogInterval(WATCHDOG_USEC=%q) = %s, want %s", tc.usec, got, tc.want)
		}
		if tc.want > 0 {
			usec, _ := strconv.ParseInt(tc.usec, 10, 64)
			half := (time.Duration(usec) * time.Microsecond) / 2
			if got > half {
				t.Fatalf("WatchdogInterval(%q) = %s exceeded half (%s)", tc.usec, got, half)
			}
		}
	}
}
