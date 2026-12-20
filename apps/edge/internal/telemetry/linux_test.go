package telemetry

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

func writeTempFixture(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write fixture %s: %v", name, err)
	}
	return p
}

func TestParseThrottledOutput(t *testing.T) {
	t.Parallel()

	flags, uv, th := ParseThrottledOutput("throttled=0x50005\n")
	if flags != 0x50005 || !uv || !th {
		t.Fatalf("got flags=0x%x uv=%v th=%v, want 0x50005 true true", flags, uv, th)
	}

	flags, uv, th = ParseThrottledOutput("throttled=0x50000")
	if flags != 0x50000 || uv || th {
		t.Fatalf("historical flags should not set active bits: uv=%v th=%v", uv, th)
	}

	flags, uv, th = ParseThrottledOutput("invalid")
	if flags != 0 || uv || th {
		t.Fatalf("invalid throttled output should return zeros, got 0x%x %v %v", flags, uv, th)
	}
}

func TestParseProcWirelessRSSI(t *testing.T) {
	t.Parallel()

	sample := `Inter-| sta-|   Quality        |   Discarded packets               | Missed | WE
 face | tus | link level noise |  nwid  crypt   frag  retry   misc | beacon | 22
 wlan0: 0000   52.  -58.  -256        0      0      0      0      0        0
`
	if got := ParseProcWirelessRSSI(sample); got != -58 {
		t.Fatalf("RSSI = %d, want -58", got)
	}
}

func TestReadThermalZoneC(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		content string
		missing bool
		want    float64
	}{
		{name: "valid", content: "51250\n", want: 51.25},
		{name: "invalid", content: "not-a-number\n", want: 0},
		{name: "empty", content: "   \n", want: 0},
		{name: "NaN", content: "NaN\n", want: 0},
		{name: "nan_lower", content: "nan\n", want: 0},
		{name: "pos_inf", content: "+Inf\n", want: 0},
		{name: "neg_inf", content: "-Inf\n", want: 0},
		{name: "inf", content: "Inf\n", want: 0},
		{name: "missing", missing: true, want: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var path string
			if tc.missing {
				path = filepath.Join(t.TempDir(), "missing-temp")
			} else {
				path = writeTempFixture(t, "temp", tc.content)
			}
			got := readThermalZoneC(path)
			if math.IsNaN(got) || math.IsInf(got, 0) {
				t.Fatalf("readThermalZoneC returned non-finite value %v", got)
			}
			if got != tc.want {
				t.Fatalf("readThermalZoneC(%q) = %v, want %v", tc.content, got, tc.want)
			}
			if _, err := json.Marshal(protocol.PiTelemetry{CPUTempC: got}); err != nil {
				t.Fatalf("json.Marshal failed for CPUTempC=%v: %v", got, err)
			}
		})
	}
}

func TestReadLoad1m(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		content string
		missing bool
		want    float64
	}{
		{name: "valid", content: "0.42 0.35 0.28 1/123 456\n", want: 0.42},
		{name: "invalid", content: "bad 0.1 0.1\n", want: 0},
		{name: "empty", content: "", want: 0},
		{name: "NaN", content: "NaN 0.10 0.05 1/50 100\n", want: 0},
		{name: "pos_inf", content: "+Inf 0.10 0.05 1/50 100\n", want: 0},
		{name: "neg_inf", content: "-Inf 0.10 0.05 1/50 100\n", want: 0},
		{name: "inf", content: "Inf 0.10 0.05 1/50 100\n", want: 0},
		{name: "missing", missing: true, want: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var path string
			if tc.missing {
				path = filepath.Join(t.TempDir(), "missing-loadavg")
			} else {
				path = writeTempFixture(t, "loadavg", tc.content)
			}
			got := readLoad1m(path)
			if math.IsNaN(got) || math.IsInf(got, 0) {
				t.Fatalf("readLoad1m returned non-finite value %v", got)
			}
			if got != tc.want {
				t.Fatalf("readLoad1m(%q) = %v, want %v", tc.content, got, tc.want)
			}
			if _, err := json.Marshal(protocol.PiTelemetry{Load1m: got}); err != nil {
				t.Fatalf("json.Marshal failed for Load1m=%v: %v", got, err)
			}
		})
	}
}

func TestReadUptimeSec(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		content string
		missing bool
		want    int64
	}{
		{name: "valid", content: "12345.67 23456.78\n", want: 12345},
		{name: "empty", content: "  \n", want: 0},
		{name: "invalid", content: "abc 10.0\n", want: 0},
		{name: "NaN", content: "NaN 10.0\n", want: 0},
		{name: "Inf", content: "+Inf 10.0\n", want: 0},
		{name: "negative", content: "-5.2 10.0\n", want: 0},
		{name: "missing", missing: true, want: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var path string
			if tc.missing {
				path = filepath.Join(t.TempDir(), "missing-uptime")
			} else {
				path = writeTempFixture(t, "uptime", tc.content)
			}
			if got := readUptimeSec(path); got != tc.want {
				t.Fatalf("readUptimeSec(%q) = %d, want %d", tc.content, got, tc.want)
			}
		})
	}
}

func TestReadMemInfoMB(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		content   string
		missing   bool
		wantUsed  int
		wantTotal int
	}{
		{
			name: "normal",
			content: `MemTotal:       524288 kB
MemFree:        100000 kB
MemAvailable:   262144 kB
`,
			wantUsed:  256,
			wantTotal: 512,
		},
		{
			name: "available_exceeds_total",
			content: `MemTotal:       524288 kB
MemAvailable:   600000 kB
`,
			wantUsed:  0,
			wantTotal: 512,
		},
		{
			name: "missing_memtotal",
			content: `MemFree:        100000 kB
MemAvailable:   262144 kB
`,
			wantUsed:  0,
			wantTotal: 0,
		},
		{
			name:      "missing_file",
			missing:   true,
			wantUsed:  0,
			wantTotal: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var path string
			if tc.missing {
				path = filepath.Join(t.TempDir(), "missing-meminfo")
			} else {
				path = writeTempFixture(t, "meminfo", tc.content)
			}
			used, total := readMemInfoMB(path)
			if used != tc.wantUsed || total != tc.wantTotal {
				t.Fatalf("readMemInfoMB() = (%d, %d), want (%d, %d)", used, total, tc.wantUsed, tc.wantTotal)
			}
		})
	}
}

func TestCollectLinuxContextCanceledSkipsExternalCommands(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	m := CollectLinuxContext(ctx)
	if m.ThrottledFlags != 0 || m.UnderVoltage || m.ThrottledNow {
		t.Fatalf("expected zero vcgencmd metrics on canceled ctx, got flags=0x%x uv=%v th=%v",
			m.ThrottledFlags, m.UnderVoltage, m.ThrottledNow)
	}
	if m.WiFiSSID != "" {
		t.Fatalf("expected empty WiFiSSID on canceled ctx, got %q", m.WiFiSSID)
	}
	if _, err := json.Marshal(m); err != nil {
		t.Fatalf("CollectLinuxContext output failed json.Marshal: %v", err)
	}
}
