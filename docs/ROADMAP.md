# Implementation Roadmap — `a1-mini-ext-camera`

This roadmap breaks the full feature set into incremental, independently verifiable vertical slices so we can bring up a real Pi Zero 2 W → OCI → Browser live stream early and layer on telemetry, Bambu integration, Oracle Object Storage media workflows, and alerting cleanly.

---

## Phase 0 — Monorepo Initialization & Architecture (Current Milestone)

**Goal:** Compiling, tested, public-ready monorepo skeleton under `github.com/worxbend/a1-mini-ext-camera` with shared contracts, `MediaStore` interface + local dev adapter, CI, OCI Docker Compose, and Pi packaging.

- [x] Architecture specification (`docs/ARCHITECTURE.md`), phased roadmap (`docs/ROADMAP.md`), and OCI setup runbook (`docs/OCI_SETUP.md`)
- [x] Public repo hygiene (`LICENSE` [MIT], `SECURITY.md`, secret-free templates)
- [x] Multi-module Go workspace (`go.work`) with `pkg/protocol`, `apps/backend`, `apps/edge`
- [x] Shared Go protocol types (`pkg/protocol`) and `MediaStore` contract (`apps/backend/internal/storage`) with tested local-disk dev driver
- [x] SolidJS v2 + TypeScript + Vite + Tailwind CSS v4 WebUI scaffold (`apps/web`)
- [x] OCI ARM64 Docker Compose stack (`deploy/oci`: Caddy + MediaMTX v1.22.1 + backend with OCI Object Storage Instance Principal config)
- [x] Pi Zero 2 W provisioning assets (`deploy/pi`: systemd unit, `edge.yaml.example`, install script)
- [x] `justfile` workflows & GitHub Actions CI (`.github/workflows/ci.yml`)

**Exit Gate:** `just check` passes locally (Go vet + race tests + `linux/arm64` cross-builds, WebUI typecheck + production build, `docker compose config`, Pi script/config validation).

---

## Phase 1 — Core Auth, MediaMTX Webhook & On-Demand Live Streaming

**Goal:** Log into the WebUI on OCI, enroll a Pi Zero 2 W camera, click Watch, wake the Pi on demand, stream encrypted SRT → MediaMTX, and view sub-second WebRTC (with LL-HLS fallback).

- **Backend (`apps/backend`):**
  - SQLite WAL store (`modernc.org/sqlite`) + embedded migrations (`users`, `sessions`, `cameras`)
  - Owner Argon2id login/logout/session middleware + first-run admin bootstrap
  - Camera CRUD + per-camera bearer token issuance & rotation
  - Edge WSS hub (register connected camera, heartbeat timeout tracking, command dispatch)
  - On-demand viewer ref-counting + configurable idle grace timer + 24/7 lock toggle
  - Short-lived SRT publish token + playback token manager and `/internal/mediamtx/auth` webhook
- **Edge (`apps/edge`):**
  - Config loader (`/etc/a1cam/edge.yaml`) + WSS client with jittered exponential backoff
  - CSI camera supervisor launching `rpicam-vid --codec h264 --inline -o - | ffmpeg -c:v copy -f mpegts srt://...`
  - Clean process group teardown on `stop_stream` / `SIGTERM`
- **WebUI (`apps/web`):**
  - Login screen + authenticated app shell
  - Camera enrollment modal (copy one-time token & `edge.yaml` snippet)
  - Multi-camera selector bar + WebRTC (WHEP) player with automatic LL-HLS (`hls.js`) fallback
  - On-demand wake-up status indicator + 24/7 mode toggle

**Exit Gate:** End-to-end live video from Pi Zero 2 W to browser over public OCI HTTPS/WebRTC; Pi stops capture automatically after idle timeout.

---

## Phase 2 — Pi Telemetry HUD & Remote Camera Controls

**Goal:** Real-time visibility into Pi Zero 2 W thermals/network and live tuning of camera settings from the WebUI.

- **Edge (`apps/edge`):**
  - 5-second Linux/Pi metrics collector (SoC temp, `vcgencmd get_throttled`, Wi-Fi RSSI/SSID, CPU/RAM, uptime, active stream bitrate/fps)
  - Dynamic camera control support (quality presets: 1080p15 / 720p24 / 480p15, 0/90/180/270° rotation, hflip/vflip, exposure/AWB, restart stream)
  - Optional thermal safety step-down above configurable temperature threshold
- **Backend (`apps/backend`):**
  - `/ws/v1/events` browser WebSocket hub broadcasting live telemetry & camera state changes
  - Persistent per-camera profile/control settings synced on reconnect
- **WebUI (`apps/web`):**
  - Translucent, toggleable telemetry HUD overlay (temp badge, throttle warning, RSSI bars, bitrate/fps)
  - Slide-over camera settings drawer (presets, orientation, exposure/AWB, restart stream)

**Exit Gate:** Changing rotation/preset in WebUI applies cleanly on Pi within ~2s; HUD reflects live CPU temp and Wi-Fi RSSI without flickering the `<video>` element.

---

## Phase 3 — Bambu Lab A1 Mini Read-Only LAN MQTT Integration

**Goal:** Live 3D print status overlaid on the camera feed and print lifecycle events driving automation.

- **Edge (`apps/edge`):**
  - Optional read-only TLS MQTT subscriber (`mqtts://<printer-ip>:8883`, `bblp` + LAN access code, `device/<serial>/report` only)
  - Parser & state normalizer for A1 mini fields (print state, job name, nozzle/bed current & target temps, layer/total layers, progress %, remaining minutes)
  - Throttled state delta forwarding to OCI over WSS
- **Backend (`apps/backend`):**
  - Printer state cache per camera + broadcast over `/ws/v1/events`
  - Print lifecycle state machine (`IDLE` → `RUNNING` → `PAUSE` / `FINISH` / `FAILED`) emitting internal domain events for Phase 4 & Phase 5
- **WebUI (`apps/web`):**
  - Compact Bambu A1 mini HUD overlay (nozzle/bed temps, layer `42/180`, progress bar, ETA, job name)

**Exit Gate:** Real A1 mini print telemetry updates in the WebUI HUD with zero inbound home firewall rules and zero MQTT write/control traffic.

---

## Phase 4 — Oracle Object Storage Media, Snapshots, Clips, Hybrid Timelapses & Quota

**Goal:** Persist all recorded media in a private Oracle Object Storage bucket (keyless Instance Principal auth), deliver via same-origin Range proxy, and enforce the 18 GB FIFO budget.

- **Backend (`apps/backend`):**
  - Native **OCI Object Storage** `MediaStore` implementation (`github.com/oracle/oci-go-sdk/v65/objectstorage`) with `InstancePrincipalConfigurationProvider` (default) + optional OCI API key config fallback
  - Same-origin HTTP Range proxy (`GET /api/v1/media/{id}/file` & `/thumb`) streaming directly from `MediaStore.GetRange`
  - Active-stream snapshot & timelapse frame extraction via `ffmpeg` from internal MediaMTX RTSP
  - MediaMTX `runOnRecordSegmentComplete` → `/internal/mediamtx/record-complete` uploader (generates thumbnail, uploads fMP4 to `cameras/<slug>/recordings/...`, deletes local staging file)
  - Async `ffmpeg` MP4 timelapse assembler on print finish (stages JPEGs locally, uploads only final MP4 + poster JPEG to OCI Object Storage, removes local staging frames)
  - FIFO byte quota pruner (default 18 GB, skips pinned items) + optional daily compressed SQLite backup to `backups/sqlite/`
- **Edge (`apps/edge`):**
  - Single-CSI-owner capture coordinator: `rpicam-still` JPEG upload when idle, bypassed automatically when streaming is active
  - Automatic timelapse frame trigger on A1 mini layer increment (or fallback time interval)
- **WebUI (`apps/web`):**
  - One-click snapshot download button & record clip toggle on live view
  - Filterable Snapshots / Clips / Timelapses gallery with inline seeking video playback, pin/unpin, download, delete, and OCI 18 GB quota meter

**Exit Gate:** Completing a print produces an MP4 timelapse stored in Oracle Object Storage (only 2 PUTs per print), playable/seekable via same-origin `/api/v1/media/{id}/file`; local staging returns to 0 bytes after upload; quota pruner respects pinned items.

---

## Phase 5 — Notifications / Alerting Engine & Production Hardening

**Goal:** Proactive alerts and battle-tested OCI/Pi operational reliability.

- **Backend (`apps/backend`):**
  - Alert channels: Telegram Bot API, Discord Webhook, and generic signed JSON Webhook
  - Cooldown-aware rules: camera offline/online, Pi overheat/throttling, print started/finished/failed, OCI Object Storage quota warning
  - Test-notification endpoint + recent alert audit log
- **WebUI (`apps/web`):**
  - Alerts & Channels settings view with "Send test alert" button and recent event history
- **Operations & Hardening:**
  - Rate limiting on login/auth endpoints, structured JSON logs, SQLite backup restore CLI command
  - GitHub Release workflow publishing checksummed `linux/arm64` binaries for Pi and OCI
  - End-to-end smoke test suite covering Instance Principal / LocalStore parity

**Exit Gate:** Unplugging the Pi or simulating high temp / print completion delivers a single deduplicated alert; full stack survives OCI & Pi reboots unattended.
