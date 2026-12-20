package auth

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/config"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

func TestPasswordHashAndVerifyBounds(t *testing.T) {
	t.Parallel()

	if _, err := HashPassword("short"); err == nil {
		t.Fatal("expected short password error")
	}
	oversized := strings.Repeat("a", maxPasswordBytes+1)
	if _, err := HashPassword(oversized); err == nil {
		t.Fatal("expected oversized password error")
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
	if VerifyPassword(oversized, hash) {
		t.Fatal("expected oversized password to be rejected by VerifyPassword")
	}
	if VerifyPassword("", hash) {
		t.Fatal("expected empty password to be rejected by VerifyPassword")
	}

	validSalt := base64.RawStdEncoding.EncodeToString(make([]byte, 16))
	validKey := base64.RawStdEncoding.EncodeToString(make([]byte, 32))
	shortSalt := base64.RawStdEncoding.EncodeToString(make([]byte, 4))
	longSalt := base64.RawStdEncoding.EncodeToString(make([]byte, 100))
	shortKey := base64.RawStdEncoding.EncodeToString(make([]byte, 8))
	longKey := base64.RawStdEncoding.EncodeToString(make([]byte, 200))

	malformed := []string{
		"prefix$argon2id$v=19$m=65536,t=3,p=2$" + validSalt + "$" + validKey,           // non-empty parts[0]
		"$argon2id$v=18$m=65536,t=3,p=2$" + validSalt + "$" + validKey,                 // wrong version
		"$argon2id$v=19$m=65536,t=3,p=2,x=1$" + validSalt + "$" + validKey,             // unknown param key
		"$argon2id$v=19$m=65536,m=65536,t=3,p=2$" + validSalt + "$" + validKey,         // duplicate param key
		"$argon2id$v=19$m=65536,t=3,p=256$" + validSalt + "$" + validKey,               // p overflows uint8
		"$argon2id$v=19$m=65536,t=3,p=0$" + validSalt + "$" + validKey,                 // p == 0
		"$argon2id$v=19$m=99999999,t=3,p=2$" + validSalt + "$" + validKey,              // m exceeds safe upper bound
		"$argon2id$v=19$m=65536,t=999,p=2$" + validSalt + "$" + validKey,               // t exceeds safe upper bound
		"$argon2id$v=19$m=65536,t=3,p=64$" + validSalt + "$" + validKey,                // p exceeds safe upper bound
		"$argon2id$v=19$m=512,t=3,p=2$" + validSalt + "$" + validKey,                   // m below safe lower bound
		"$argon2id$v=19$m=65536,t=3$" + validSalt + "$" + validKey,                     // missing p
		"$argon2id$v=19$m=65536,t=3,p=2$" + shortSalt + "$" + validKey,                 // salt too short
		"$argon2id$v=19$m=65536,t=3,p=2$" + longSalt + "$" + validKey,                  // salt too long
		"$argon2id$v=19$m=65536,t=3,p=2$" + validSalt + "$" + shortKey,                 // key too short
		"$argon2id$v=19$m=65536,t=3,p=2$" + validSalt + "$" + longKey,                  // key too long
	}
	for _, enc := range malformed {
		if VerifyPassword("correct-horse-battery-staple", enc) {
			t.Fatalf("expected malformed/oversized PHC hash %q to be rejected", enc)
		}
	}
}

func TestRateLimiterBoundedEvictionAndRetryAfter(t *testing.T) {
	t.Parallel()

	rl := NewRateLimiter(2, 60) // 1 token per second
	base := time.Now()
	if !rl.allowAt("1.2.3.4", base) || !rl.allowAt("1.2.3.4", base) {
		t.Fatal("expected first two burst requests allowed")
	}
	ok, retryAfter := rl.allowWithRetryAt("1.2.3.4", base)
	if ok || retryAfter <= 0 || retryAfter > 2*time.Second {
		t.Fatalf("expected denied with ~1s retry-after, got ok=%v retry=%v", ok, retryAfter)
	}
	// Waiting exactly retryAfter must allow the next request.
	if ok, _ := rl.allowWithRetryAt("1.2.3.4", base.Add(retryAfter)); !ok {
		t.Fatalf("expected allowed after waiting retryAfter=%v", retryAfter)
	}

	// Hard cap 4096 with bounded LRU eviction.
	rlCap := NewRateLimiter(1, 60)
	for i := range maxRateLimiterBuckets + 500 {
		rlCap.allowAt(fmt.Sprintf("ip-%d", i), base.Add(time.Duration(i)*time.Millisecond))
	}
	if len(rlCap.buckets) != maxRateLimiterBuckets {
		t.Fatalf("bucket count = %d, want hard cap %d", len(rlCap.buckets), maxRateLimiterBuckets)
	}
	if rlCap.lru.Len() != maxRateLimiterBuckets {
		t.Fatalf("lru len = %d, want %d", rlCap.lru.Len(), maxRateLimiterBuckets)
	}
	if _, exists := rlCap.buckets["ip-0"]; exists {
		t.Fatal("expected oldest key ip-0 to be evicted")
	}
	if _, exists := rlCap.buckets[fmt.Sprintf("ip-%d", maxRateLimiterBuckets+499)]; !exists {
		t.Fatal("expected newest key to remain in limiter")
	}
}

func TestTokenManagerMediaMTXMatrixAndRevokeCamera(t *testing.T) {
	t.Parallel()

	tm := NewTokenManager("internal-secret-xyz")
	pub := tm.MintPublishToken("cam-1", "cam_a1mini", time.Minute)
	play := tm.MintPlaybackToken("cam-1", "cam_a1mini", time.Minute)
	pubCam2 := tm.MintPublishToken("cam-2", "cam_other", time.Minute)
	emptyPathTok := tm.MintPublishToken("cam-empty", "", time.Minute)

	// Valid SRT publish
	if !tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "publish", Path: "cam_a1mini", Protocol: "srt", User: "edge", Password: pub,
	}) {
		t.Fatal("expected valid SRT publish token allowed")
	}

	// Strict publish binding: non-SRT protocol, wrong user, empty path, or empty StreamPath rejected.
	if tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "publish", Path: "cam_a1mini", Protocol: "rtsp", User: "edge", Password: pub,
	}) {
		t.Fatal("expected publish token denied for non-srt protocol")
	}
	if tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "publish", Path: "cam_a1mini", Protocol: "srt", User: "notedge", Password: pub,
	}) {
		t.Fatal("expected publish token denied for non-edge user")
	}
	if tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "publish", Path: "", Protocol: "srt", User: "edge", Password: emptyPathTok,
	}) {
		t.Fatal("expected empty path denied even if token had empty StreamPath")
	}

	// Publish token must NOT work on another path or for reading.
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

	// Valid WHEP Bearer token and iOS Safari LL-HLS query token.
	if !tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "read", Path: "cam_a1mini", Protocol: "webrtc", Token: play,
	}) {
		t.Fatal("expected valid WHEP read token allowed")
	}
	if !tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "read", Path: "cam_a1mini", Protocol: "hls", Query: "token=" + play,
	}) {
		t.Fatal("expected valid HLS query token allowed")
	}

	// Browser read token must NOT work for "playback" action or non-internal "rtsp" / "srt" read.
	if tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "playback", Path: "cam_a1mini", Protocol: "webrtc", Token: play,
	}) {
		t.Fatal("expected playback action denied for read token")
	}
	if tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "read", Path: "cam_a1mini", Protocol: "rtsp", Token: play,
	}) {
		t.Fatal("expected non-internal rtsp read denied for browser playback token")
	}
	if tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "read", Path: "cam_a1mini", Protocol: "srt", Token: play,
	}) {
		t.Fatal("expected srt read denied for browser playback token")
	}

	// Valid internal API + internal RTSP (with non-empty path).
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

	// RevokeCamera removes all publish, playback, and upload tokens for cam-1 without touching cam-2.
	upRevoke := tm.MintUploadToken("cam-1", "snapshot", "", 0, time.Minute)
	tm.RevokeCamera("cam-1")

	if tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "publish", Path: "cam_a1mini", Protocol: "srt", User: "edge", Password: pub,
	}) {
		t.Fatal("expected revoked cam-1 publish token denied")
	}
	if tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "read", Path: "cam_a1mini", Protocol: "webrtc", Token: play,
	}) {
		t.Fatal("expected revoked cam-1 playback token denied")
	}
	if _, ok := tm.ConsumeUploadToken(upRevoke); ok {
		t.Fatal("expected revoked cam-1 upload token denied")
	}
	if !tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "publish", Path: "cam_other", Protocol: "srt", User: "edge", Password: pubCam2,
	}) {
		t.Fatal("expected cam-2 publish token to remain valid after revoking cam-1")
	}
}

func TestTokenManagerBoundedCapacityAndLRUEviction(t *testing.T) {
	t.Parallel()

	// 1. Burst minting beyond default hard cap (4096) keeps memory strictly bounded.
	tmBurst := NewTokenManager("internal")
	firstTok := tmBurst.MintPlaybackToken("cam-1", "cam_a1mini", time.Hour)
	var lastTok string
	for range maxScopedTokens + 500 {
		lastTok = tmBurst.MintPlaybackToken("cam-1", "cam_a1mini", time.Hour)
	}
	if len(tmBurst.tokens) != maxScopedTokens || tmBurst.lru.Len() != maxScopedTokens {
		t.Fatalf("token cap violated: map=%d lru=%d want=%d", len(tmBurst.tokens), tmBurst.lru.Len(), maxScopedTokens)
	}
	if tmBurst.ValidateMediaMTX(protocol.MediaMTXAuthRequest{Action: "read", Path: "cam_a1mini", Protocol: "webrtc", Token: firstTok}) {
		t.Fatal("expected oldest untouched token to be evicted under burst")
	}
	if !tmBurst.ValidateMediaMTX(protocol.MediaMTXAuthRequest{Action: "read", Path: "cam_a1mini", Protocol: "webrtc", Token: lastTok}) {
		t.Fatal("expected newest token to remain valid")
	}

	// 2. LRU ordering: validating an older token protects it over an untouched newer token.
	tmLRU := NewTokenManager("internal")
	tmLRU.maxTokens = 3
	t1 := tmLRU.MintPlaybackToken("cam-1", "cam_a1", time.Hour)
	t2 := tmLRU.MintPlaybackToken("cam-1", "cam_a1", time.Hour)
	t3 := tmLRU.MintPlaybackToken("cam-1", "cam_a1", time.Hour)
	// Touch t1 so t2 becomes the LRU entry.
	if !tmLRU.ValidateMediaMTX(protocol.MediaMTXAuthRequest{Action: "read", Path: "cam_a1", Protocol: "webrtc", Token: t1}) {
		t.Fatal("expected t1 valid before eviction")
	}
	t4 := tmLRU.MintPlaybackToken("cam-1", "cam_a1", time.Hour)
	if len(tmLRU.tokens) != 3 || tmLRU.lru.Len() != 3 {
		t.Fatalf("expected map/lru len 3, got %d/%d", len(tmLRU.tokens), tmLRU.lru.Len())
	}
	if tmLRU.ValidateMediaMTX(protocol.MediaMTXAuthRequest{Action: "read", Path: "cam_a1", Protocol: "webrtc", Token: t2}) {
		t.Fatal("expected LRU token t2 to be evicted")
	}
	for name, tok := range map[string]string{"t1": t1, "t3": t3, "t4": t4} {
		if !tmLRU.ValidateMediaMTX(protocol.MediaMTXAuthRequest{Action: "read", Path: "cam_a1", Protocol: "webrtc", Token: tok}) {
			t.Fatalf("expected %s to remain valid", name)
		}
	}

	// 3. Expired tokens are pruned before evicting live tokens.
	tmExp := NewTokenManager("internal")
	tmExp.maxTokens = 3
	liveOldest := tmExp.MintPlaybackToken("cam-1", "cam_a1", time.Hour)
	_ = tmExp.MintPlaybackToken("cam-1", "cam_a1", -time.Second) // expired
	_ = tmExp.MintPlaybackToken("cam-1", "cam_a1", -time.Second) // expired
	liveNewest := tmExp.MintPlaybackToken("cam-1", "cam_a1", time.Hour)
	if len(tmExp.tokens) != 2 || tmExp.lru.Len() != 2 {
		t.Fatalf("expected expired tokens pruned leaving 2 live tokens, got map=%d lru=%d", len(tmExp.tokens), tmExp.lru.Len())
	}
	if !tmExp.ValidateMediaMTX(protocol.MediaMTXAuthRequest{Action: "read", Path: "cam_a1", Protocol: "webrtc", Token: liveOldest}) {
		t.Fatal("expected liveOldest preserved after expired tokens were pruned")
	}
	if !tmExp.ValidateMediaMTX(protocol.MediaMTXAuthRequest{Action: "read", Path: "cam_a1", Protocol: "webrtc", Token: liveNewest}) {
		t.Fatal("expected liveNewest valid")
	}

	// 4. Explicit Prune keeps map and LRU list consistent.
	_ = tmExp.MintPlaybackToken("cam-1", "cam_a1", -time.Second)
	tmExp.Prune()
	if len(tmExp.tokens) != 2 || tmExp.lru.Len() != 2 {
		t.Fatalf("expected Prune to remove expired entry cleanly, got map=%d lru=%d", len(tmExp.tokens), tmExp.lru.Len())
	}
}

func TestConfigTrustedProxies(t *testing.T) {
	t.Parallel()

	defaults, err := config.ParseTrustedProxies("")
	if err != nil {
		t.Fatalf("ParseTrustedProxies default failed: %v", err)
	}
	cfg := config.Config{TrustedProxies: defaults}
	for _, trusted := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1", "10.0.0.5", "172.18.0.2", "192.168.1.10", "fd00::1"} {
		if !cfg.IsTrustedProxy(netip.MustParseAddr(trusted)) {
			t.Fatalf("expected %s to be trusted by default", trusted)
		}
	}
	for _, untrusted := range []string{"1.1.1.1", "8.8.8.8", "2001:4860:4860::8888"} {
		if cfg.IsTrustedProxy(netip.MustParseAddr(untrusted)) {
			t.Fatalf("expected %s to NOT be trusted by default", untrusted)
		}
	}
	if cfg.IsTrustedProxy(netip.Addr{}) {
		t.Fatal("expected invalid Addr to NOT be trusted")
	}

	none, err := config.ParseTrustedProxies("none")
	if err != nil || len(none) != 0 {
		t.Fatalf("ParseTrustedProxies(none) = %v err=%v", none, err)
	}
	if (config.Config{TrustedProxies: none}).IsTrustedProxy(netip.MustParseAddr("127.0.0.1")) {
		t.Fatal("expected none to disable all trusted proxies")
	}

	custom, err := config.ParseTrustedProxies("203.0.113.10, 10.20.0.0/16")
	if err != nil || len(custom) != 2 {
		t.Fatalf("ParseTrustedProxies custom = %v err=%v", custom, err)
	}
	customCfg := config.Config{TrustedProxies: custom}
	if !customCfg.IsTrustedProxy(netip.MustParseAddr("203.0.113.10")) || !customCfg.IsTrustedProxy(netip.MustParseAddr("10.20.30.40")) {
		t.Fatal("expected custom trusted proxies to match")
	}
	if customCfg.IsTrustedProxy(netip.MustParseAddr("203.0.113.11")) {
		t.Fatal("expected non-matching IP to be untrusted")
	}

	if _, err := config.ParseTrustedProxies("not-an-ip"); err == nil {
		t.Fatal("expected invalid trusted proxy entry to return error")
	}
}

func TestConsumeUploadTokenPreservesNonUploadTokens(t *testing.T) {
	t.Parallel()

	tm := NewTokenManager("internal-secret-xyz")
	pub := tm.MintPublishToken("cam-1", "cam_a1mini", time.Minute)
	play := tm.MintPlaybackToken("cam-1", "cam_a1mini", time.Minute)
	expiredUpload := tm.MintUploadToken("cam-1", "snapshot", "", 0, -time.Second)

	// Attempting to consume a publish or playback token as an upload token must fail WITHOUT revoking them.
	if _, ok := tm.ConsumeUploadToken(pub); ok {
		t.Fatal("expected ConsumeUploadToken to reject publish token")
	}
	if _, ok := tm.ConsumeUploadToken(play); ok {
		t.Fatal("expected ConsumeUploadToken to reject playback token")
	}

	// Both tokens must still validate normally via MediaMTX afterwards.
	if !tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "publish", Path: "cam_a1mini", Protocol: "srt", User: "edge", Password: pub,
	}) {
		t.Fatal("expected publish token to remain valid after rejected ConsumeUploadToken")
	}
	if !tm.ValidateMediaMTX(protocol.MediaMTXAuthRequest{
		Action: "read", Path: "cam_a1mini", Protocol: "webrtc", Token: play,
	}) {
		t.Fatal("expected playback token to remain valid after rejected ConsumeUploadToken")
	}

	// Expired upload token is rejected and pruned from the map.
	if _, ok := tm.ConsumeUploadToken(expiredUpload); ok {
		t.Fatal("expected expired upload token to be rejected")
	}
	tm.mu.Lock()
	_, stillPresent := tm.tokens[expiredUpload]
	tm.mu.Unlock()
	if stillPresent {
		t.Fatal("expected expired upload token to be removed on ConsumeUploadToken")
	}
}

func TestTokenGeneratorsAndHashToken(t *testing.T) {
	t.Parallel()

	// Known SHA-256 vector for empty input.
	const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	if got := HashToken(""); got != emptySHA256 {
		t.Fatalf("HashToken(\"\") = %q, want %q", got, emptySHA256)
	}

	camPlain1, camHash1, err := GenerateCameraToken()
	if err != nil {
		t.Fatalf("GenerateCameraToken #1 failed: %v", err)
	}
	camPlain2, camHash2, err := GenerateCameraToken()
	if err != nil {
		t.Fatalf("GenerateCameraToken #2 failed: %v", err)
	}
	if !strings.HasPrefix(camPlain1, "a1cam_") || len(camPlain1) <= len("a1cam_")+32 {
		t.Fatalf("unexpected camera token format: %q", camPlain1)
	}
	if camPlain1 == camPlain2 || camHash1 == camHash2 {
		t.Fatal("expected distinct camera tokens across calls")
	}
	if camHash1 != HashToken(camPlain1) || camHash1 != strings.ToLower(camHash1) {
		t.Fatalf("camera token hash mismatch: %q vs %q", camHash1, HashToken(camPlain1))
	}
	if decoded, err := hex.DecodeString(camHash1); err != nil || len(decoded) != 32 {
		t.Fatalf("camera token hash is not 32-byte hex: len=%d err=%v", len(decoded), err)
	}

	sessPlain1, sessHash1, err := GenerateSessionToken()
	if err != nil {
		t.Fatalf("GenerateSessionToken #1 failed: %v", err)
	}
	sessPlain2, sessHash2, err := GenerateSessionToken()
	if err != nil {
		t.Fatalf("GenerateSessionToken #2 failed: %v", err)
	}
	if strings.HasPrefix(sessPlain1, "a1cam_") || len(sessPlain1) < 40 {
		t.Fatalf("unexpected session token format: %q", sessPlain1)
	}
	if sessPlain1 == sessPlain2 || sessHash1 == sessHash2 {
		t.Fatal("expected distinct session tokens across calls")
	}
	if sessHash1 != HashToken(sessPlain1) || sessHash1 != strings.ToLower(sessHash1) {
		t.Fatalf("session token hash mismatch: %q vs %q", sessHash1, HashToken(sessPlain1))
	}
	if decoded, err := hex.DecodeString(sessHash1); err != nil || len(decoded) != 32 {
		t.Fatalf("session token hash is not 32-byte hex: len=%d err=%v", len(decoded), err)
	}
}

func TestRateLimiterPublicAllowAndAllowWithRetry(t *testing.T) {
	t.Parallel()

	rl := NewRateLimiter(2, 60)
	if !rl.Allow("client-a") || !rl.Allow("client-a") {
		t.Fatal("expected first two Allow calls for client-a to succeed")
	}
	if rl.Allow("client-a") {
		t.Fatal("expected third immediate Allow call for client-a to be denied")
	}
	// Separate key has an independent bucket.
	if !rl.Allow("client-b") {
		t.Fatal("expected first Allow call for client-b to succeed")
	}

	// AllowWithRetry returns zero retry-after while tokens remain and positive duration when denied.
	rlRetry := NewRateLimiter(1, 30)
	if ok, retry := rlRetry.AllowWithRetry("client-c"); !ok || retry != 0 {
		t.Fatalf("first AllowWithRetry = (%v, %v), want (true, 0)", ok, retry)
	}
	if ok, retry := rlRetry.AllowWithRetry("client-c"); ok || retry <= 0 {
		t.Fatalf("second AllowWithRetry = (%v, %v), want (false, >0)", ok, retry)
	}

	// Zero refill rate and non-positive burst clamp cleanly.
	rlStatic := NewRateLimiter(0, 0)
	if ok, retry := rlStatic.AllowWithRetry("client-d"); !ok || retry != 0 {
		t.Fatalf("clamped burst first AllowWithRetry = (%v, %v), want (true, 0)", ok, retry)
	}
	if ok, retry := rlStatic.AllowWithRetry("client-d"); ok || retry != time.Hour {
		t.Fatalf("zero-refill second AllowWithRetry = (%v, %v), want (false, 1h)", ok, retry)
	}
}

func TestValidateMediaMTXFailClosedEmptyInternalTokenAndUnsupportedActions(t *testing.T) {
	t.Parallel()

	// Empty internalMTXToken must fail closed for internal API and internal RTSP requests.
	tmEmpty := NewTokenManager("")
	emptyInternalReqs := []protocol.MediaMTXAuthRequest{
		{Action: "api", User: "internal", Password: ""},
		{Action: "api", Token: ""},
		{Action: "read", Protocol: "rtsp", Path: "cam_a1mini", User: "internal", Password: ""},
		{Action: "read", Protocol: "rtsp", Path: "cam_a1mini", Token: ""},
	}
	for _, req := range emptyInternalReqs {
		if tmEmpty.ValidateMediaMTX(req) {
			t.Fatalf("expected fail-closed denial with empty internalMTXToken for %+v", req)
		}
	}

	// Unsupported actions (metrics, pprof) must always be denied, even with internal credentials or valid scoped tokens.
	tm := NewTokenManager("internal-secret-xyz")
	pub := tm.MintPublishToken("cam-1", "cam_a1mini", time.Minute)
	play := tm.MintPlaybackToken("cam-1", "cam_a1mini", time.Minute)

	for _, action := range []string{"metrics", "pprof"} {
		reqs := []protocol.MediaMTXAuthRequest{
			{Action: action, User: "internal", Password: "internal-secret-xyz"},
			{Action: action, Token: "internal-secret-xyz"},
			{Action: action, Path: "cam_a1mini", Protocol: "srt", User: "edge", Password: pub},
			{Action: action, Path: "cam_a1mini", Protocol: "webrtc", Token: play},
		}
		for _, req := range reqs {
			if tm.ValidateMediaMTX(req) {
				t.Fatalf("expected unsupported action %q denied for %+v", action, req)
			}
		}
	}
}
