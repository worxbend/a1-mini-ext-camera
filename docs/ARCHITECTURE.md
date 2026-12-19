# Architecture — A1 Mini External Camera (`a1-mini-ext-camera`)

This document is the hardened architectural specification for the **A1 Mini External Camera** public monorepo (`github.com/worxbend/a1-mini-ext-camera`): a self-hosted, multi-camera 3D-printer monitoring platform built for a **Raspberry Pi Zero 2 W** inside the passively cooled [A1Mini-PiZero-Cam](https://github.com/w0rxbend/FreeCAD-Projects/tree/main/A1Mini-PiZero-Cam) enclosure, pushing hardware-encoded H.264 video to a public **Oracle Cloud Infrastructure (OCI) ARM64 VM**, persisting recordings/snapshots/timelapses in **Oracle Object Storage**, and streaming to a private **SolidJS v2 WebUI**.

---

## 1. Design Decisions Summary

| Area | Decision | Rationale |
|---|---|---|
| **Repository** | Public MIT-licensed monorepo under `github.com/worxbend/a1-mini-ext-camera` | Open-source hygiene, zero committed secrets, reproducible OCI/Pi templates |
| **Edge hardware** | Raspberry Pi Zero 2 W (quad-core `linux/arm64`, 512 MB RAM, passive cooling) + M12 CSI camera | Hardware VideoCore IV H.264 encoder + 64-bit ARMv8 headroom without active fan cooling |
| **Access model** | Private single-owner monitoring (1–3 concurrent viewers, multi-camera schema from day one) | Strong auth boundary, zero unintended public exposure |
| **Media plane** | **MediaMTX v1.22.1** (`linux/arm64`, scratch image, zero transcoding) + thin Go control-plane backend | Battle-tested SRT/WebRTC/LL-HLS router; internal Control API (`:9997`) enables per-camera dynamic recording |
| **Streaming lifecycle** | On-demand wake-up with idle grace timeout (default 60s) + optional 24/7 lock toggle | Protects passively cooled Pi thermals and saves home uplink bandwidth when nobody is watching |
| **Transport protocols** | **SRT** (AES-encrypted UDP, `8890/udp`) Pi → OCI via `rpicam-vid \| ffmpeg`; **WebRTC/WHEP** (`8189/udp+tcp`) primary + **LL-HLS** fallback OCI → browser | Resilient over 2.4 GHz home Wi-Fi with ARQ recovery; sub-second browser latency; ICE-TCP + LL-HLS cover restrictive NATs |
| **Bambu A1 mini integration** | Pi edge agent subscribes to local A1 mini **LAN MQTT** (`8883/tcp` TLS, strictly read-only, optional leaf cert SHA-256 pin) and merges partial delta reports before relaying over outbound WSS | Zero inbound home firewall ports; works without LAN-Only Developer Mode; triggers print timelapses automatically |
| **Recorded media storage** | **Oracle Object Storage** (single private bucket, Native OCI Go SDK + **Instance Principals** — zero static keys on VM; local-disk adapter for local dev & optional API-key fallback) | Keeps VM boot disk tiny, zero static cloud credentials on OCI, fits inside OCI's **20 GB / 50k req/mo Always Free** tier |
| **Media delivery** | Same-origin backend **HTTP Range proxy** (`/api/v1/media/{id}/file` → OCI `GetObject`) | Zero bucket CORS config, zero PAR API calls against the 50k/mo ceiling, instant session revocation, identical dev/prod behavior |
| **Recording & timelapse** | **Hybrid** with ephemeral local staging: idle print timelapses via layer-change/interval JPEGs staged locally on OCI and assembled into MP4 before upload; MediaMTX fMP4 clips detected by backend staging watcher, uploaded immediately, and deleted locally | Works cleanly with upstream scratch MediaMTX image (no shell hooks), minimizes Pi heat, reduces a 200-layer print from ~600 OCI calls to **2 PUTs** |
| **Retention & backups** | Backend FIFO byte quota (default **18 GB** safe margin under 20 GB Always Free, skipping pinned items) + optional daily `zstd`-compressed SQLite backup (`VACUUM INTO`) to the same bucket | Deterministic ceiling that prevents Always Free overages and protects metadata |
| **Backend & edge stack** | **Go 1.26** (`go.work` multi-module: `pkg/protocol`, `apps/edge`, `apps/backend`) | Single static CGO-free `linux/arm64` binaries, ~15 MB RAM on Pi, shared wire types, pure-Go `sd_notify` watchdog |
| **WebUI stack** | **SolidJS v2** + TypeScript + Vite + Tailwind CSS v4 (`pnpm`), served statically by Caddy | Fine-grained reactivity for 1 Hz telemetry/printer HUD updates without re-rendering `<video>` elements |
| **Metadata DB** | **SQLite** (pure-Go `modernc.org/sqlite`, WAL mode, single-writer pool + read pool) on local OCI Docker volume | Zero external DB container, CGO-free `arm64` builds, zero `SQLITE_BUSY` contention |
| **Auth** | Built-in Argon2id owner login (`HttpOnly` cookie session + login rate limiting) + per-camera revocable bearer tokens + MediaMTX `authHTTPAddress` webhook | Dynamic short-lived publish/playback tokens; zero static playback/publish passwords |
| **Deployment** | OCI: self-contained Docker Compose (Caddy + MediaMTX + Go backend); Pi: static `arm64` binary + `systemd` (`Type=notify`, `WatchdogSec=30`) + install script | Fast, repeatable updates with zero Docker RAM overhead on the 512 MB Pi |

---

## 2. System Topology

```mermaid
flowchart LR
    subgraph HomeLAN["Home LAN (Zero Inbound Ports)"]
        A1["Bambu Lab A1 mini<br/>Local MQTT TLS :8883<br/>(Read-Only Delta Reports)"]
        subgraph Pi["Raspberry Pi Zero 2 W (linux/arm64 · 512 MB RAM)"]
            Cam["M12 CSI Camera"]
            Edge["a1cam-edge (Go)<br/>systemd Type=notify + sd_notify"]
            Cap["rpicam-vid | ffmpeg (SRT)<br/>OR rpicam-still (JPEG)"]
            Cam --> Cap
            Edge --> Cap
            A1 -- "LAN MQTT (TLS)" --> Edge
        end
    end

    subgraph OCI["Public OCI ARM64 VM (Docker Compose)"]
        Caddy["Caddy :80/:443<br/>Auto-TLS + Static WebUI<br/>+ Reverse Proxy (Location rewrite)"]
        Backend["a1cam-backend (Go)<br/>Auth · WSS Hub · SQLite WAL<br/>Staging Uploader · ffmpeg · Alerts<br/>Range Media Proxy"]
        MTX["MediaMTX v1.22.1 (scratch)<br/>SRT :8890/udp · WebRTC :8189/udp+tcp<br/>Internal RTSP :8554 · API :9997"]
        DBVol[("Local Volumes<br/>SQLite WAL (/data/db)<br/>Ephemeral Staging (/data/staging)")]

        Caddy -- "/api/*, /ws/*, /agent/*" --> Backend
        Caddy -- "/whep/*, /hls/* (Location rewrite)" --> MTX
        MTX -- "POST /internal/mediamtx/auth" --> Backend
        Backend -- "Control API :9997 (record toggle)" --> MTX
        Backend <--> DBVol
        MTX -- "Staged fMP4 segments" --> DBVol
    end

    ObjStore[("Oracle Object Storage<br/>Private Bucket (a1cam-media)<br/>Keyless Instance Principal Auth<br/>18 GB FIFO Quota")]

    Browser["Owner Browser<br/>SolidJS v2 WebUI"]

    Edge <-- "Outbound WSS :443<br/>(Heartbeats, Commands, Telemetry)" --> Caddy
    Edge -- "HTTPS JPEG Frame Upload" --> Caddy
    Cap -- "AES-Encrypted SRT H.264 :8890/udp" --> MTX
    Backend <-- "Native OCI Go SDK<br/>PutObject / GetObject (Range) / DeleteObject" --> ObjStore
    Browser <-- "HTTPS / WSS :443" --> Caddy
    MTX -- "WebRTC SRTP :8189/udp+tcp<br/>(or LL-HLS :443)" --> Browser
```

---

## 3. Hardened Protocol & Proxy Contracts

### 3.1 Caddy Reverse Proxy & MediaMTX Subpath Rewriting

MediaMTX returns root-relative `Location` headers on WHEP session creation (`201 Created` → `Location: /cam_<slug>/whep/<uuid>`) and HLS redirects (`Location: /cam_<slug>/`). Without rewriting `Location`, Trickle ICE `PATCH` and teardown `DELETE` requests miss `/whep/*` and hit Caddy's SPA fallback.

`deploy/oci/Caddyfile` enforces official MediaMTX prefix rewriting:
- `handle_path /whep/*` → `reverse_proxy mediamtx:8889 { header_down Location ^/ /whep/ }`
- `handle_path /hls/*` → `reverse_proxy mediamtx:8888 { header_down Location ^/ /hls/ }`
- Query strings carrying playback tokens (`?token=...`) are redacted from Caddy/backend access logs.

### 3.2 SRT Encryption vs. Per-Session Authentication

MediaMTX separates SRT payload encryption from publisher authentication:
1. **AES Transport Encryption:** Configured via `MTX_PATHDEFAULTS_SRTPUBLISHPASSPHRASE` (`A1CAM_SRT_PASSPHRASE`, 10–79 chars, recommended 32+ random chars). `apps/backend` reads the same env var and delivers it to authenticated Pi agents inside `StartStreamCommand` over TLS WSS — the Pi never persists the SRT passphrase on disk.
2. **Per-Session Publisher Authentication:** `apps/backend` mints a short-lived, camera-scoped `PublishToken` (TTL 5 minutes, bound to `cam_<slug>`). `apps/edge` passes it using the standard SRT `streamid` syntax:
   ```text
   srt://<host>:8890?mode=caller&latency=200000&passphrase=<passphrase>&streamid=#!::m=publish,r=cam_<slug>,u=edge,s=<publish_token>
   ```
   MediaMTX extracts `action=publish`, `path=cam_<slug>`, `user=edge`, `password=<publish_token>`, and `POST`s to `http://backend:8080/internal/mediamtx/auth`.

### 3.3 Browser Playback Auth (WebRTC/WHEP & iOS Safari LL-HLS)

- **WebRTC (WHEP primary):** Browser sends `POST /whep/cam_<slug>/whep` with `Authorization: Bearer <playback_token>` (and `?token=<playback_token>` if needed for subsequent Trickle ICE `PATCH`/`DELETE`).
- **LL-HLS (fallback, including iOS Safari):** Native Safari `<video>` cannot attach custom `Authorization` headers to `.m3u8`/`.m4s` segment requests, so the browser requests `/hls/cam_<slug>/index.m3u8?token=<playback_token>`. MediaMTX propagates query parameters to `/internal/mediamtx/auth` (`req.Query`), where `apps/backend` validates the short-lived, camera-scoped HMAC/random token.
- **Internal Control API & RTSP:** MediaMTX `api: yes` (`:9997`) and `rtsp: yes` (`:8554`) stay strictly on the internal Docker bridge network and also pass through `/internal/mediamtx/auth` using an internal backend-only secret (`A1CAM_INTERNAL_MTX_TOKEN` or per-process generated token).

### 3.4 Orientation & Pi Zero 2 W ISP Hardware Limits

Raspberry Pi `libcamera` / `rpicam-vid` **only supports `0` and `180` degree hardware rotation** (plus `--hflip` and `--vflip`). Passing `--rotation 90` or `270` fails with `transforms requiring transpose not supported`.
- **0° / 180° + hflip / vflip:** Applied in the Pi VideoCore ISP before H.264 encoding (zero CPU cost; live stream, snapshots, and recordings are already correctly oriented).
- **90° / 270°:** Pi captures at `0°` (zero CPU penalty), WebUI applies CSS rotation in the player viewport, and OCI `ffmpeg` injects MP4 display-matrix rotation metadata (`-metadata:s:v:0 rotate=90|270`) during timelapse/clip finalization with zero transcoding.

### 3.5 Single-CSI-Owner Rule & Media Staging Pipeline

1. **Camera idle (`rpicam-vid` not running):** `a1cam-edge` acquires its local CSI mutex, invokes `rpicam-still` for a single JPEG frame, uploads via `POST /agent/v1/frames`, and releases the mutex. If `start_stream` arrives mid-capture, the mutex finishes the ~300 ms still cleanly before launching `rpicam-vid`.
2. **Camera actively streaming (`rpicam-vid` holds CSI):** `a1cam-edge` **never** runs `rpicam-still`. `a1cam-backend` extracts snapshots and timelapse frames directly from `rtsp://mediamtx:8554/cam_<slug>` via `ffmpeg -vframes 1`.
3. **Ephemeral staging → Oracle Object Storage (no shell hooks in MediaMTX):**
   - Because `bluenviron/mediamtx:1.22.1` is a `scratch` image (no `/bin/sh` or `curl`), MediaMTX writes fMP4 segments to `/data/staging/recordings/<path>/...` and `apps/backend` runs a **Staging Uploader & Reconciler** goroutine:
     - Tracks segment files in `/data/staging/recordings/` and waits until MediaMTX finishes writing a segment (detected via newer segment creation, recording stop, or file-size/mtime quiescence + valid fMP4 `moov`/box check).
     - Generates a JPEG thumbnail via `ffmpeg`, uploads the `.mp4` and `.jpg` to Oracle Object Storage (`cameras/<slug>/recordings/YYYY/MM/<id>.mp4`), inserts the `media_items` row in SQLite, runs the FIFO quota check, and deletes the staged file.
     - On startup, automatically reconciles any orphaned completed segments left behind by a container crash.
   - **Print timelapses:** Raw per-layer JPEGs accumulate in `/data/staging/timelapses/<job_id>/`. On print finish (`RUNNING` → `FINISH` or `FAILED` with ≥2 frames), `apps/backend` assembles an H.264 MP4 + poster thumbnail via `ffmpeg`, uploads **2 objects** to `cameras/<slug>/timelapses/YYYY/MM/<job_id>.mp4` (+ `.jpg`), deletes the staged JPEGs, and notifies browsers/alerts.

### 3.6 Bambu Lab A1 Mini Read-Only LAN MQTT State Merging

- `a1cam-edge` connects over TLS 1.2+ to `mqtts://<printer.host>:8883` (`username: bblp`, `password: <access_code>`) and subscribes **only** to `device/<serial>/report`.
- **Optional certificate pinning:** Because the A1 mini uses a self-signed certificate without the LAN IP in SAN, `printer.tls_sha256` lets the user pin the exact SHA-256 fingerprint of the printer's leaf cert (when omitted, TLS encryption is still enforced for LAN traffic with an explicit warning logged).
- **Stateful delta merging:** Bambu's `report` topic emits **partial JSON deltas** (only changed fields). `apps/edge` maintains an in-memory `PrinterState` struct, merges only present non-nil fields from each incoming JSON frame, and forwards throttled full normalized snapshots (at most 1 Hz, or immediately on `gcode_state` / `layer_num` transitions) to OCI over WSS.
- **Strictly read-only:** `apps/edge` never publishes to `device/<serial>/request` (including no `pushall` writes by default), guaranteeing zero risk of printer interference or Authorization Control lockouts.

---

## 4. OCI Always Free Capacity & Cost Budget

Oracle Cloud Always Free Object Storage provides **20 GB combined storage**, **50,000 API requests/month**, and **10 TB/month outbound egress**.

| Workload (Typical Heavy Single-Printer Month) | Objects Created | OCI API Requests / mo | Storage Impact |
|---|---|---|---|
| 30 print timelapses (avg 250 layers each, staged locally on OCI VM) | 30 MP4 + 30 thumbnails = 60 | ~60 `PutObject` | ~300–600 MB |
| 100 manual snapshots | 100 JPG + 100 thumbnails = 200 | ~200 `PutObject` | ~50 MB |
| 40 recorded H.264 clips (5-min segments @ 2.2 Mbps ≈ 82 MB each) | 40 MP4 + 40 thumbnails = 80 | ~80 `PutObject` | ~3.3 GB |
| 30 daily `zstd` SQLite backups (rolling 14-day retention) | 30 uploads + 30 deletes | ~60 | < 20 MB |
| WebUI gallery browsing & video playback (~100 views × avg 5 range reads) | — | ~500–1,500 `GetObject` | 0 |
| FIFO quota pruning | ~50 deletes | ~50 `DeleteObject` | Keeps total ≤ **18 GB** |
| **Total Monthly Footprint** | **~370 objects** | **~1,000–2,000 / 50,000 (4%)** | **Capped at 18 / 20 GB** |

---

## 5. Failure Modes & Recovery Matrix

| Failure Mode | Detection | Automatic Recovery / Safeguard |
|---|---|---|
| **Pi Wi-Fi drop or OCI restart** | WSS ping/pong timeout (15s) or SRT disconnect | `a1cam-edge` stops orphaned `rpicam-vid`/`ffmpeg` cleanly, reconnects WSS with jittered exponential backoff (1s → 30s); backend marks camera offline and fires cooldown-guarded offline alert after grace window (e.g. 60s). |
| **Pi `a1cam-edge` hang or crash** | `systemd` `Type=notify` + `WatchdogSec=30` | Pure-Go `sd_notify` stops pinging → systemd kills & restarts daemon (`RestartSec=3`); process-group teardown ensures no zombie `rpicam-vid` keeps CSI locked. |
| **Pi passive-cooling overheat** | 5s `/sys/class/thermal` + `vcgencmd get_throttled` poll | ≥ `warn_temp_c` (72 °C): HUD warning + alert. ≥ `step_down_temp_c` (82 °C): automatic step-down to `480p15` (or pause if sustained). |
| **Pi SD card exhaustion / wear** | No local video buffering on Pi; `journald` volatile/capped | Zero video written to SD card; only tiny logs capped by `journald`. |
| **Viewer closes tab without clean logout** | Browser `/ws/v1/events` disconnect or watch heartbeat TTL (30s) | Viewer refcount decrements automatically → after `A1CAM_IDLE_GRACE_SEC` (60s), backend sends `stop_stream` (unless 24/7 mode is enabled). |
| **OCI Object Storage transient 429/5xx** | Upload error in `MediaStore.Put` | Exponential retry (up to 5 attempts) while segment remains safely in `/data/staging`; startup reconciler retries any pending files after restart. |
| **OCI backend crash mid-upload or mid-timelapse** | Orphan files in `/data/staging` on startup | Reconciler uploads completed recordings, resumes or finalizes orphaned timelapse folders (>1 frame), and cleans stale partial files older than 24h. |
| **SQLite `SQLITE_BUSY` under load** | Concurrent WSS heartbeats + API + pruner | Pure-Go `modernc.org/sqlite` with `WAL`, `busy_timeout=5000`, `synchronous=NORMAL`, `foreign_keys=ON`, and dedicated single-writer DB handle (`MaxOpenConns(1)`) + read pool. |
| **WebRTC UDP blocked by corporate/cellular NAT** | WHEP ICE failure / timeout (5s) | Attempt ICE-TCP (`8189/tcp`), then seamlessly fall back to **LL-HLS** (`hls.js` / native Safari) over HTTPS `443/tcp`. |
| **Brute-force login against public OCI URL** | Per-IP + per-account token bucket rate limiter | Returns `429 Too Many Requests` + Argon2id cost slows offline/online guessing; constant-time password/token comparison. |

---

## 6. SQLite Schema & Data Model (WAL Mode)

Embedded versioned SQL migrations live in `apps/backend/internal/store/migrations/`:

```sql
CREATE TABLE users (
    id            TEXT PRIMARY KEY,
    username      TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    created_at    TEXT NOT NULL
);

CREATE TABLE sessions (
    token_hash TEXT PRIMARY KEY,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE TABLE cameras (
    id                    TEXT PRIMARY KEY,
    slug                  TEXT NOT NULL UNIQUE,
    name                  TEXT NOT NULL,
    token_hash            TEXT NOT NULL UNIQUE,
    mode                  TEXT NOT NULL DEFAULT 'on_demand', -- on_demand | always_on
    profile_json          TEXT NOT NULL,
    controls_json         TEXT NOT NULL,
    timelapse_config_json TEXT NOT NULL,
    last_seen_at          TEXT,
    created_at            TEXT NOT NULL
);

CREATE TABLE media_items (
    id           TEXT PRIMARY KEY,
    camera_id    TEXT NOT NULL REFERENCES cameras(id) ON DELETE CASCADE,
    kind         TEXT NOT NULL, -- snapshot | recording | timelapse
    title        TEXT NOT NULL,
    object_key   TEXT NOT NULL UNIQUE,
    thumb_key    TEXT NOT NULL DEFAULT '',
    content_type TEXT NOT NULL,
    size_bytes   INTEGER NOT NULL,
    duration_sec INTEGER NOT NULL DEFAULT 0,
    pinned       INTEGER NOT NULL DEFAULT 0,
    meta_json    TEXT NOT NULL DEFAULT '{}',
    created_at   TEXT NOT NULL
);
CREATE INDEX idx_media_items_created ON media_items(pinned, created_at);
CREATE INDEX idx_media_items_camera  ON media_items(camera_id, kind, created_at DESC);

CREATE TABLE alert_channels (
    id          TEXT PRIMARY KEY,
    kind        TEXT NOT NULL, -- telegram | discord | webhook
    name        TEXT NOT NULL,
    config_json TEXT NOT NULL,
    enabled     INTEGER NOT NULL DEFAULT 1,
    created_at  TEXT NOT NULL
);

CREATE TABLE alert_events (
    id         TEXT PRIMARY KEY,
    camera_id  TEXT REFERENCES cameras(id) ON DELETE SET NULL,
    rule_key   TEXT NOT NULL, -- camera_offline | pi_overheat | print_finished | print_failed | quota_warn
    dedupe_key TEXT NOT NULL,
    message    TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE INDEX idx_alert_events_dedupe ON alert_events(dedupe_key, created_at DESC);
```

---

## 7. Security & Threat Model Summary

1. **Public Repo Hygiene:** Zero secrets, IPs, domains, OCIDs, or access codes committed. `deploy/oci/.env` and `deploy/pi/edge.yaml` are `.gitignore`d; only `.example` templates are tracked.
2. **Owner Auth:** Argon2id password hash, 256-bit random session cookie (`HttpOnly`, `Secure`, `SameSite=Lax`), Origin/Fetch-Metadata CSRF guard, per-IP login rate limiter.
3. **Device Auth:** Per-camera bearer token (`a1cam_<32-byte-base64url>`), SHA-256 hashed in SQLite, revocable/rotatable individually without impacting other cameras.
4. **MediaMTX Zero-Trust:** `/internal/mediamtx/auth` is never routed by Caddy, validates every `publish`, `read`, and internal `api` call, and fails closed (`401`) on unknown/expired tokens.
5. **Keyless Cloud Storage:** Native OCI Go SDK `InstancePrincipalConfigurationProvider` scoped by Dynamic Group + IAM Policy to a single private bucket (`a1cam-media`).
6. **Least Privilege Processes:** Backend container runs as non-root UID `10001`; Pi daemon runs as unprivileged `a1cam` user (`SupplementaryGroups=video render`, `ProtectSystem=strict`, `NoNewPrivileges=true`).

---

## 8. API & Realtime Contract Surface

- **Auth:** `POST /api/v1/auth/login`, `POST /api/v1/auth/logout`, `GET /api/v1/auth/me`
- **Cameras & Streaming:**
  - `GET/POST /api/v1/cameras`, `GET/PATCH/DELETE /api/v1/cameras/{id}`, `POST /api/v1/cameras/{id}/rotate-token`
  - `POST /api/v1/cameras/{id}/watch` (registers viewer lease, wakes on-demand stream, returns WHEP/HLS URLs + short-lived playback token)
  - `DELETE /api/v1/cameras/{id}/watch` (releases viewer lease immediately on tab close/switch)
  - `POST /api/v1/cameras/{id}/controls` (quality preset, orientation/flip, EV/AWB, 24/7 mode, restart stream)
  - `POST /api/v1/cameras/{id}/snapshot`
  - `POST /api/v1/cameras/{id}/recording/start|stop` (calls internal MediaMTX Control API `:9997`)
- **Media Gallery (Oracle Object Storage):**
  - `GET /api/v1/media` (cursor/filter by camera, kind, pinned; includes `used_bytes` and `quota_bytes`)
  - `GET /api/v1/media/{id}/file` & `GET /api/v1/media/{id}/thumb` (same-origin HTTP Range proxy to OCI `GetObject`)
  - `PATCH /api/v1/media/{id}` (pin/unpin, rename)
  - `DELETE /api/v1/media/{id}` (deletes from Oracle Object Storage + SQLite)
- **Alerts:** `GET/POST/PATCH/DELETE /api/v1/alerts/channels`, `POST /api/v1/alerts/channels/{id}/test`, `GET /api/v1/alerts/events`
- **Browser Realtime Stream:** `GET /ws/v1/events` (camera online/stream state, Pi telemetry, Bambu A1 mini status, media/timelapse notifications)
- **Edge Agent Uplink:** `GET /agent/v1/ws`, `POST /agent/v1/frames`
- **Internal MediaMTX Hook (Docker-network only):** `POST /internal/mediamtx/auth`
