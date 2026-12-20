package telemetry

import (
	"context"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

// CollectLinux reads host thermal, vcgencmd throttling, Wi-Fi RSSI/SSID, load, memory, and uptime metrics.
// Missing files or commands on non-Pi dev hosts degrade gracefully to zero values.
func CollectLinux() protocol.PiTelemetry {
	return CollectLinuxContext(context.Background())
}

// CollectLinuxContext reads host metrics while honoring ctx cancellation for external commands
// (vcgencmd and iwgetid). Missing files or commands on non-Pi dev hosts degrade gracefully.
func CollectLinuxContext(ctx context.Context) protocol.PiTelemetry {
	if ctx == nil {
		ctx = context.Background()
	}
	var t protocol.PiTelemetry
	t.CPUTempC = readThermalZoneC("/sys/class/thermal/thermal_zone0/temp")
	t.Load1m = readLoad1m("/proc/loadavg")
	t.UptimeSec = readUptimeSec("/proc/uptime")
	t.MemUsedMB, t.MemTotalMB = readMemInfoMB("/proc/meminfo")
	t.ThrottledFlags, t.UnderVoltage, t.ThrottledNow = readVcgencmdThrottled(ctx)
	t.WiFiRSSIdBm = readProcWirelessRSSI("/proc/net/wireless")
	t.WiFiSSID = readWiFiSSID(ctx)
	return t
}

// ParseThrottledOutput parses `vcgencmd get_throttled` output (e.g. "throttled=0x50005").
func ParseThrottledOutput(out string) (flags uint32, underVoltage, throttledNow bool) {
	s := strings.TrimSpace(out)
	if _, after, ok := strings.Cut(s, "="); ok {
		s = strings.TrimSpace(after)
	}
	s = strings.TrimPrefix(strings.ToLower(s), "0x")
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return 0, false, false
	}
	flags = uint32(v)
	underVoltage = (flags & 0x1) != 0
	throttledNow = (flags & 0x4) != 0
	return flags, underVoltage, throttledNow
}

// ParseProcWirelessRSSI extracts the dBm signal level from /proc/net/wireless content.
func ParseProcWirelessRSSI(content string) int {
	lines := strings.Split(content, "\n")
	for _, line := range lines[min(2, len(lines)):] {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		// Field 3 is signal level (e.g. "-58." on Raspberry Pi wlan0).
		raw := strings.TrimSuffix(fields[3], ".")
		if v, err := strconv.Atoi(raw); err == nil && v != 0 {
			return v
		}
	}
	return 0
}

func readVcgencmdThrottled(parent context.Context) (uint32, bool, bool) {
	if parent.Err() != nil {
		return 0, false, false
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "vcgencmd", "get_throttled").Output()
	if err != nil {
		return 0, false, false
	}
	return ParseThrottledOutput(string(out))
}

func readProcWirelessRSSI(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return ParseProcWirelessRSSI(string(b))
}

func readWiFiSSID(parent context.Context) string {
	if parent.Err() != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "iwgetid", "-r").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func readThermalZoneC(path string) float64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	milli, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
	if err != nil || math.IsNaN(milli) || math.IsInf(milli, 0) {
		return 0
	}
	return milli / 1000.0
}

func readLoad1m(path string) float64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return 0
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

func readUptimeSec(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return 0
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return int64(v)
}

func readMemInfoMB(path string) (usedMB, totalMB int) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0
	}
	var totalKB, availKB int64
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			totalKB, _ = strconv.ParseInt(fields[1], 10, 64)
		case "MemAvailable:":
			availKB, _ = strconv.ParseInt(fields[1], 10, 64)
		}
	}
	if totalKB <= 0 {
		return 0, 0
	}
	usedKB := max(totalKB-availKB, 0)
	return int(usedKB / 1024), int(totalKB / 1024)
}
