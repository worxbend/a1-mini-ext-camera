package telemetry

import "testing"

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
