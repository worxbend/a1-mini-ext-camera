package auth

import (
	"testing"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

func TestPasswordHashAndVerify(t *testing.T) {
	t.Parallel()

	if _, err := HashPassword("short"); err == nil {
		t.Fatal("expected short password error")
	}

	hash, err := HashPassword("correct-horse-battery-staple")
	if err != nil {
		t.Fatalf("HashPassword failed: %v", err)
	}
	if !VerifyPassword("correct-horse-battery-staple", hash) {
		t.Fatal("expected valid password to verify")
	}
	if VerifyPassword("wrong-password", hash) {
		t.Fatal("expected wrong password to fail verification")
	}
}

func TestRateLimiter(t *testing.T) {
	t.Parallel()

	rl := NewRateLimiter(2, 60)
	base := time.Now()
	if !rl.allowAt("1.2.3.4", base) || !rl.allowAt("1.2.3.4", base) {
		t.Fatal("expected first two burst requests allowed")
	}
	if rl.allowAt("1.2.3.4", base) {
		t.Fatal("expected third immediate request to be rate-limited")
	}
	if !rl.allowAt("1.2.3.4", base.Add(2*time.Second)) {
		t.Fatal("expected refill after 2s")
	}
}

func TestTokenManagerMediaMTXMatrix(t *testing.T) {
	t.Parallel()

	tm := NewTokenManager("internal-secret-xyz")
	pub := tm.MintPublishToken("cam-1", "cam_a1mini", time.Minute)
	play := tm.MintPlaybackToken("cam-1", "cam_a1mini", time.Minute)

	// Valid SRT publish
	if !tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "publish", Path: "cam_a1mini", Protocol: "srt", User: "edge", Password: pub,
	}) {
		t.Fatal("expected valid SRT publish token allowed")
	}

	// Publish token must NOT work on another path or for reading
	if tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "publish", Path: "cam_other", Protocol: "srt", User: "edge", Password: pub,
	}) {
		t.Fatal("expected wrong path denied")
	}
	if tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "read", Path: "cam_a1mini", Protocol: "webrtc", Token: pub,
	}) {
		t.Fatal("expected publish token denied for read")
	}

	// Valid WHEP Bearer token
	if !tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "read", Path: "cam_a1mini", Protocol: "webrtc", Token: play,
	}) {
		t.Fatal("expected valid WHEP read token allowed")
	}

	// Valid iOS Safari LL-HLS query token
	if !tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "read", Path: "cam_a1mini", Protocol: "hls", Query: "token=" + play,
	}) {
		t.Fatal("expected valid HLS query token allowed")
	}

	// Valid internal API + internal RTSP
	if !tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "api", User: "internal", Password: "internal-secret-xyz",
	}) {
		t.Fatal("expected internal MediaMTX API allowed")
	}
	if !tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "read", Protocol: "rtsp", Path: "cam_a1mini", User: "internal", Password: "internal-secret-xyz",
	}) {
		t.Fatal("expected internal MediaMTX RTSP allowed")
	}

	// One-time upload token
	up := tm.MintUploadToken("cam-1", "timelapse", "job-1", 42, time.Minute)
	st, ok := tm.ConsumeUploadToken(up)
	if !ok || st.LayerNum != 42 || st.PrintJobID != "job-1" {
		t.Fatalf("unexpected upload token result: ok=%v st=%+v", ok, st)
	}
	if _, ok := tm.ConsumeUploadToken(up); ok {
		t.Fatal("expected one-time upload token to be rejected on second use")
	}
}
