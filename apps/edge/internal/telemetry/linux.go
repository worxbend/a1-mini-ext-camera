package telemetry

import (
	"os"
	"strconv"
	"strings"

	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

// CollectLinux reads host thermal, load, memory, and uptime metrics from /sys and /proc.
// Missing files on non-Pi hosts degrade gracefully to zero values.
func CollectLinux() protocol.PiTelemetry {
	var t protocol.PiTelemetry
	t.CPUTempC = readThermalZoneC("/sys/class/thermal/thermal_zone0/temp")
	t.Load1m = readLoad1m("/proc/loadavg")
	t.UptimeSec = readUptimeSec("/proc/uptime")
	t.MemUsedMB, t.MemTotalMB = readMemInfoMB("/proc/meminfo")
	return t
}

func readThermalZoneC(path string) float64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	milli, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
	if err != nil {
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
	if err != nil {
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
	if err != nil {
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
