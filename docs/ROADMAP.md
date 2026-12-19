# Implementation Roadmap — `a1-mini-ext-camera`

Each phase delivers a complete, testable vertical slice with explicit package ownership, acceptance tests, and exit gates. No phase depends on unverified assumptions or external manual hacks.

---

## Phase 0 — Monorepo Initialization, Hardened Architecture & Core Contracts (Complete)

**Goal:** Compiling, race-tested, public-ready monorepo under `github.com/worxbend/a1-mini-ext-camera` with verified edge/cloud contracts, real `sd_notify` support, and CI gates.

- [x] Hardened architecture ([docs/ARCHITECTURE.md](ARCHITECTURE.md)), failure-modes matrix, Always Free capacity budget, SQLite DDL, and OCI runbook ([docs/OCI_SETUP.md](OCI_SETUP.md))
- [x] Public repo hygiene (`LICENSE` [MIT], `SECURITY.md`, secret-free `.example` templates)
- [x] Multi-module Go workspace (`go.work`): `pkg/protocol`, `apps/backend`, `apps/edge`
- [x] Wire contracts (`pkg/protocol`): WSS envelopes, Pi ISP (`0/180`) vs viewer (`90/270`) orientation split, standard `#!::` SRT `streamid` builder, MediaMTX auth webhook DTOs
- [x] Storage contract (`apps/backend/internal/storage`): `MediaStore` interface + tested `LocalStore` Range driver + canonical OCI object/backup key builders
- [x] Pure-Go `sd_notify` client (`apps/edge/internal/systemd`) wired into `a1cam-edge` for `Type=notify` + `WatchdogSec=30`
- [x] SolidJS v2 + TypeScript 7 + Vite 8 + Tailwind CSS v4 WebUI scaffold (`apps/web`)
- [x] Hardened OCI Compose (`deploy/oci`: Caddy `Location` rewrite for WHEP/HLS, MediaMTX internal Control API `:9997` + SRT passphrase + ICE-TCP, ephemeral `a1cam_staging` volume)
- [x] Hardened Pi provisioning (`deploy/pi`: `Type=notify` systemd unit with `MemoryHigh=256M`/`MemoryMax=340M`, `edge.yaml.example`, `install.sh`)
- [x] `justfile` & GitHub Actions CI (`.github/workflows/ci.yml`)

**Exit Gate:** `just check` passes locally and in GitHub Actions CI.

---

## Phase 1 — Core Auth, SQLite WAL, MediaMTX Webhook & On-Demand Live Streaming

**Goal:** Log into the WebUI on OCI, enroll a Pi Zero 2 W camera, click Watch, wake the Pi on demand, push AES-encrypted SRT → MediaMTX, and watch sub-second WebRTC (with ICE-TCP & LL-HLS fallback).

### Concrete Deliverables
- **Backend (`apps/backend`):**
  - `internal/store/`: pure-Go `modernc.org/sqlite` connection manager (`WAL`, `busy_timeout=5000`, `foreign_keys=ON`, single writer + read pool) + embedded SQL migrations (`users`, `sessions`, `cameras`)
  - `internal/auth/`: Argon2id password hashing, first-run owner bootstrap (`A1CAM_ADMIN_USER`, `A1CAM_ADMIN_PASSWORD`), `HttpOnly`/`Secure`/`SameSite=Lax` cookie middleware, Origin/Fetch-Metadata CSRF guard, per-IP login rate limiter
  - `internal/tokens/`: camera bearer token generator (`a1cam_<random>`, SHA-256 stored) + short-lived HMAC/in-memory SRT publish & WHEP/HLS playback tokens (bound to `cam_<slug>` + action)
  - `internal/hub/`: Edge WSS connection registry, heartbeat monitor, viewer lease ref-counter + idle grace timer (`A1CAM_IDLE_GRACE_SEC`) + 24/7 lock toggle
  - `internal/httpapi/`: auth routes, camera CRUD + token rotation, `POST/DELETE /api/v1/cameras/{id}/watch`, `/agent/v1/ws`, and live `/internal/mediamtx/auth` (validating SRT `streamid`, WHEP `Bearer`, HLS `?token=`, and internal MediaMTX API/RTSP secret)
- **Edge (`apps/edge`):**
  - `internal/wsclient/`: authenticated WSS client with jittered exponential backoff (1s → 30s) and `hello`/heartbeat loop
  - `internal/camera/`: CSI mutex + process-group supervisor running `rpicam-vid --codec h264 --inline -o - | ffmpeg -f h264 -i - -c:v copy -f mpegts "srt://..."` with clean `SIGINT`/`SIGTERM` process-group teardown
- **WebUI (`apps/web`):**
  - Login page + session check + logout
  - Multi-camera header switcher + "Add Camera" modal (displays one-time bearer token + ready-to-paste `edge.yaml`)
  - `VideoPlayer` component: WHEP WebRTC client (with Trickle ICE & 5s timeout) → automatic LL-HLS (`hls.js` / native Safari `?token=`) fallback + viewer lease heartbeat & `beforeunload`/`pagehide` release
  - On-demand wake-up spinner & 24/7 lock toggle

### Verification & Exit Gate
- Unit + integration tests (`go test -race`): Argon2id login/rate-limit, SQLite WAL migrations, viewer ref-count wake/idle-stop state machine, MediaMTX webhook allow/deny matrix (publish, WHEP read, HLS query token, expired/wrong-camera token).
- End-to-end live test: Pi Zero 2 W → OCI → Browser WebRTC stream starts within ~3s of opening WebUI and cleanly stops `rpicam-vid` after idle grace expires.

---

## Phase 2 — Pi Telemetry HUD, Remote Camera Controls & Thermal Guardrails

**Goal:** Real-time visibility into Pi Zero 2 W thermals/Wi-Fi and live remote tuning of camera settings from the WebUI without video flicker.

### Concrete Deliverables
- **Edge (`apps/edge`):**
  - Extend `internal/telemetry/` with `vcgencmd get_throttled` bitmask decoding (`UnderVoltage`, `ThrottledNow`), Wi-Fi SSID/RSSI (`/proc/net/wireless` or `iw`), and active stream bitrate/fps reporting
  - Handle `update_controls` & `restart_stream`: apply ISP controls (`0`/`180` rotation, `hflip`, `vflip`, `ev`, `awb`) and quality presets (`1080p15`, `720p24`, `480p15`) via clean pipeline restart
  - Thermal guardrail loop: emit overheat warning at `warn_temp_c` (72 °C); auto step-down to `480p15` if sustained above `step_down_temp_c` (82 °C)
- **Backend (`apps/backend`):**
  - `GET /ws/v1/events` browser WebSocket hub fanning out per-camera online status, stream state, and 5s Pi telemetry
  - `POST /api/v1/cameras/{id}/controls` persisting validated `StreamProfile` + `CameraControls` + `mode` in SQLite and pushing live updates to connected edge agents (and syncing automatically on edge reconnect)
- **WebUI (`apps/web`):**
  - Fine-grained SolidJS v2 `createStore` subscribed to `/ws/v1/events`
  - Toggleable translucent telemetry HUD (SoC °C color pill, throttle/under-voltage warning badge, Wi-Fi RSSI, bitrate/fps, uptime)
  - Slide-over camera settings drawer (preset selector, `0/90/180/270°` rotation with CSS viewer rotation for `90/270`, hflip/vflip, EV slider, AWB selector, restart stream)

### Verification & Exit Gate
- Unit tests for thermal step-down hysteresis, `vcgencmd` flag decoding, and `controls` persistence/sync on reconnect.
- Changing preset or rotation in WebUI applies within ~2s; HUD updates live without remounting or stuttering the `<video>` element.

---

## Phase 3 — Bambu Lab A1 Mini Read-Only LAN MQTT Integration

**Goal:** Live 3D print telemetry overlaid on the camera feed and print lifecycle events ready to drive automated timelapses and alerts.

### Concrete Deliverables
- **Edge (`apps/edge`):**
  - `internal/bambu/`: read-only TLS MQTT client (`eclipse/paho.mqtt.golang`) subscribing strictly to `device/<serial>/report` on LAN port `8883`, with optional SHA-256 leaf cert pinning (`printer.tls_sha256`) and auto-reconnect
  - Stateful partial-delta JSON merger: merges only present fields from Bambu `print` payloads into persistent `protocol.PrinterState` without resetting omitted fields to zero
  - Throttled dispatcher forwarding normalized `printer_state` over WSS (1 Hz max, immediate on `gcode_state` or `layer_num` transitions)
- **Backend (`apps/backend`):**
  - In-memory printer state cache per camera broadcast over `/ws/v1/events`
  - Print lifecycle detector (`IDLE` → `RUNNING` → `PAUSE` / `FINISH` / `FAILED`) emitting internal events (`PrintStarted`, `LayerAdvanced`, `PrintFinished`, `PrintFailed`) for Phases 4 & 5
- **WebUI (`apps/web`):**
  - Compact Bambu A1 mini HUD overlay (nozzle/bed current & target °C, `Layer 42 / 180`, progress bar, ETA, subtask filename)

### Verification & Exit Gate
- Replay unit tests against real captured Bambu A1 mini partial-delta MQTT fixtures proving fields never flicker to zero and lifecycle transitions fire accurately.
- Live A1 mini print status updates in WebUI with zero inbound home ports and zero MQTT publish traffic.

---

## Phase 4 — Oracle Object Storage Media, Snapshots, Clips, Hybrid Timelapses & Quota

**Goal:** Store all durable snapshots, H.264 recordings, timelapses, and optional SQLite backups in a private Oracle Object Storage bucket (keyless Instance Principal auth), stream via same-origin Range proxy, and enforce the 18 GB FIFO budget.

### Concrete Deliverables
- **Backend (`apps/backend`):**
  - `internal/storage/oci.go`: Native OCI Go SDK (`github.com/oracle/oci-go-sdk/v65/objectstorage`) implementing `MediaStore` with `InstancePrincipalConfigurationProvider` (default) + optional `api_key` fallback, retry/backoff on 429/5xx, and multipart upload for large clips
  - `internal/mediamtx/client.go`: Internal MediaMTX Control API (`:9997`) client to toggle `record: true/false` per camera path
  - `internal/media/staging.go`: Staging Uploader & Startup Reconciler watching `/data/staging/recordings/` (generates JPEG thumbnail via `ffmpeg`, injects `90/270` MP4 rotation metadata if configured, uploads MP4 + thumb to Oracle Object Storage, inserts `media_items`, deletes staged local file)
  - `internal/media/timelapse.go`: Hybrid timelapse coordinator (receives idle JPEGs on `POST /agent/v1/frames`, OR extracts active-stream frames via `ffmpeg` from `rtsp://mediamtx:8554/cam_<slug>`; stages locally in `/data/staging/timelapses/<job_id>/`; assembles H.264 MP4 + poster JPEG on print end; uploads 2 objects to OCI Object Storage; cleans staging dir)
  - `internal/media/quota.go`: FIFO byte quota enforcer (default 18 GB, skips `pinned = 1` items, deletes oldest items from Oracle Object Storage + SQLite) + optional daily `VACUUM INTO` + `zstd` SQLite backup to `backups/sqlite/`
  - `internal/httpapi/media.go`: `GET /api/v1/media`, `GET /api/v1/media/{id}/file` & `/thumb` (same-origin HTTP `Range` proxy forwarding to `MediaStore.GetRange` with `206 Partial Content`), `PATCH /api/v1/media/{id}` (pin/rename), `DELETE /api/v1/media/{id}`
- **Edge (`apps/edge`):**
  - Single-CSI-owner still capture handler (`capture_frame` → `rpicam-still` → `POST /agent/v1/frames` only when stream is idle; returns `busy_streaming` otherwise so backend extracts from MediaMTX)
  - Automatic layer-increment / interval timelapse trigger when `printer.enabled` is active and CSI is idle
- **WebUI (`apps/web`):**
  - One-click snapshot button & live Record Clip start/stop toggle on the player toolbar
  - Media Gallery view (Snapshots / Clips / Timelapses tabs, inline seeking `<video>` playback, pin/unpin, download, delete, OCI 18 GB quota progress bar)

### Verification & Exit Gate
- Parity tests running the full media/Range-proxy/timelapse/quota test suite against `LocalStore` + mocked OCI Object Storage client (including startup crash-recovery reconciliation and pinned-item preservation).
- End-to-end verification on OCI ARM64 VM: print completion uploads 2 objects to private OCI bucket via Instance Principals, plays/seeks in browser via `/api/v1/media/{id}/file`, and leaves `/data/staging` empty.

---

## Phase 5 — Notifications / Alerting Engine & Production Hardening

**Goal:** Proactive deduplicated alerts and unattended production reliability across OCI and Pi reboots.

### Concrete Deliverables
- **Backend (`apps/backend`):**
  - `internal/alerts/`: Telegram Bot API, Discord Webhook, and generic HMAC-signed JSON Webhook notifiers
  - Cooldown-guarded rules: camera offline/online (with grace window), Pi overheat/throttling, print started/finished/failed, OCI storage quota warning (>90%)
  - `GET/POST/PATCH/DELETE /api/v1/alerts/channels`, `POST /api/v1/alerts/channels/{id}/test`, `GET /api/v1/alerts/events`
  - Backup restore subcommand (`a1cam-backend -restore-backup ...`) and structured request logging with token redaction
- **WebUI (`apps/web`):**
  - Alerts & Channels settings view with channel editor, "Send test alert" button, and recent alert event log
- **Release & Ops:**
  - `.github/workflows/release.yml`: tagged releases building checksummed `linux/arm64` binaries for `a1cam-edge` and `a1cam-backend`
  - End-to-end smoke test suite + reboot resilience verification on OCI VM and Pi Zero 2 W

### Verification & Exit Gate
- Simulated offline, overheat, and print-complete events deliver single cooldown-deduplicated notifications across Telegram/Discord/Webhook; full OCI + Pi stack recovers automatically after reboot.
