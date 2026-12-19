# Architecture — A1 Mini External Camera (`a1-mini-ext-camera`)

This document defines the end-to-end architecture for the **A1 Mini External Camera** public monorepo (`github.com/worxbend/a1-mini-ext-camera`): a self-hosted, multi-camera 3D-printer monitoring platform built for a **Raspberry Pi Zero 2 W** inside the passively cooled [A1Mini-PiZero-Cam](https://github.com/w0rxbend/FreeCAD-Projects/tree/main/A1Mini-PiZero-Cam) enclosure, pushing hardware-encoded H.264 video to a public **Oracle Cloud Infrastructure (OCI) ARM64 VM**, persisting recordings/snapshots/timelapses in **Oracle Object Storage**, and streaming to a private **SolidJS v2 WebUI**.

---

## 1. Design Decisions Summary

| Area | Decision | Rationale |
|---|---|---|
| **Repository** | Public MIT-licensed monorepo under `github.com/worxbend/a1-mini-ext-camera` | Clean open-source layout, zero committed secrets, documented OCI/Pi templates |
| **Edge hardware** | Raspberry Pi Zero 2 W (quad-core `linux/arm64`, 512 MB RAM, passive cooling) + M12 CSI camera | Hardware VideoCore IV H.264 encoder + 64-bit ARMv8 headroom without active fan cooling |
| **Access model** | Private single-owner monitoring (1–3 concurrent viewers, multi-camera schema from day one) | Strong auth boundary, zero unintended public exposure |
| **Media plane** | **MediaMTX** (`linux/arm64`, zero transcoding) + thin Go control-plane backend | Battle-tested SRT/WebRTC/LL-HLS router; custom code focuses on control, auth, telemetry, and media workflows |
| **Streaming lifecycle** | On-demand wake-up with idle grace timeout + optional 24/7 lock toggle | Protects passively cooled Pi thermals and saves home uplink bandwidth when nobody is watching |
| **Transport protocols** | **SRT** (AES-encrypted UDP, `8890/udp`) Pi → OCI; **WebRTC/WHEP** (`8189/udp`) primary + **LL-HLS** fallback OCI → browser | Resilient over home Wi-Fi with ARQ recovery (`rpicam-vid \| ffmpeg`); sub-second browser latency |
| **Bambu A1 mini integration** | Pi edge agent subscribes to local A1 mini **LAN MQTT** (`8883/tcp` TLS, strictly read-only) and relays state over outbound WSS | Zero inbound home firewall ports; works without LAN-Only Developer Mode; triggers print timelapses automatically |
| **Recorded media storage** | **Oracle Object Storage** (single private bucket, Native OCI Go SDK + **Instance Principals** — zero static keys on VM; local-disk adapter for local dev & optional API-key fallback) | Stays off the VM boot disk, zero static cloud credentials on OCI, fits comfortably inside OCI's **20 GB / 50k req/mo Always Free** tier |
| **Media delivery** | Same-origin backend **HTTP Range proxy** (`/api/v1/media/{id}/file` → OCI `GetObject`) | Zero bucket CORS config, zero PAR API calls against the 50k/mo ceiling, instant session revocation, identical dev/prod behavior |
| **Recording & timelapse** | **Hybrid** with ephemeral local staging: idle print timelapses via layer-change/interval JPEGs staged locally on OCI and assembled into MP4 before upload; MediaMTX fMP4 clips uploaded immediately on segment complete and deleted from staging | Minimizes Pi heat during multi-hour prints AND reduces a 200-layer print from ~600 OCI requests to **2 PUTs** (MP4 + thumbnail) |
| **Retention & backups** | Backend FIFO byte quota (default **18 GB** safe margin under 20 GB Always Free, skipping pinned items) + optional daily SQLite backup to the same bucket | Deterministic ceiling that prevents Always Free overages |
| **Backend & edge stack** | **Go** (`go.work` multi-module: `pkg/protocol`, `apps/edge`, `apps/backend`) | Single static CGO-free `linux/arm64` binaries, tiny RAM footprint on Pi, shared wire types |
| **WebUI stack** | **SolidJS v2** + TypeScript + Vite + Tailwind CSS v4 (`pnpm`), served statically by Caddy | Fine-grained reactivity for 1 Hz telemetry/printer HUD updates without re-rendering video elements |
| **Metadata DB** | **SQLite** (pure-Go, WAL mode) on local OCI Docker volume (+ optional daily backup to Oracle Object Storage) | Zero external DB container, CGO-free `arm64` builds, sub-millisecond reads |
| **Auth** | Built-in Argon2id owner login (`HttpOnly` cookie session) + per-camera revocable bearer tokens + MediaMTX `authHTTPAddress` webhook | Dynamic short-lived publish/playback tokens; zero static MediaMTX credentials |
| **Deployment** | OCI: self-contained Docker Compose (Caddy + MediaMTX + Go backend); Pi: static `arm64` binary + `systemd` + hardware watchdog + install script | Fast, repeatable updates with zero Docker RAM overhead on the 512 MB Pi |

---

## 2. System Topology

```mermaid
flowchart LR
    subgraph HomeLAN["Home LAN (Zero Inbound Ports)"]
        A1["Bambu Lab A1 mini<br/>Local MQTT TLS :8883<br/>(Read-Only)"]
        subgraph Pi["Raspberry Pi Zero 2 W (linux/arm64)"]
            Cam["M12 CSI Camera"]
            Edge["a1cam-edge (Go)<br/>systemd + watchdog"]
            Cap["rpicam-vid | ffmpeg (SRT)<br/>OR rpicam-still (JPEG)"]
            Cam --> Cap
            Edge --> Cap
            A1 -- "LAN MQTT (TLS)" --> Edge
        end
    end

    subgraph OCI["Public OCI ARM64 VM (Docker Compose)"]
        Caddy["Caddy :443<br/>Auto-TLS + Static WebUI<br/>+ Reverse Proxy"]
        Backend["a1cam-backend (Go)<br/>Auth · WSS Hub · SQLite<br/>Timelapse/ffmpeg · Alerts<br/>Range Media Proxy"]
        MTX["MediaMTX v1.22.1<br/>SRT :8890/udp<br/>WebRTC :8189/udp · LL-HLS"]
        DBVol[("Local Volume<br/>SQLite WAL + Ephemeral Staging")]

        Caddy -- "/api/*, /ws/*, /agent/*" --> Backend
        Caddy -- "/whep/*, /hls/*" --> MTX
        MTX -- "POST /internal/mediamtx/auth" --> Backend
        Backend <--> DBVol
        MTX -- "Staged fMP4 segments" --> DBVol
    end

    ObjStore[("Oracle Object Storage<br/>Private Bucket (a1cam-media)<br/>Instance Principal Auth<br/>18 GB FIFO Quota")]

    Browser["Owner Browser<br/>SolidJS v2 WebUI"]

    Edge <-- "Outbound WSS :443<br/>(Heartbeats, Commands, Telemetry)" --> Caddy
    Edge -- "HTTPS JPEG Snapshot Upload" --> Caddy
    Cap -- "Encrypted SRT H.264 :8890/udp" --> MTX
    Backend <-- "Native OCI Go SDK<br/>PutObject / GetObject (Range) / DeleteObject" --> ObjStore
    Browser <-- "HTTPS / WSS :443" --> Caddy
    MTX -- "WebRTC SRTP :8189/udp<br/>(or LL-HLS :443)" --> Browser
```

---

## 3. Monorepo Layout

```text
a1-mini-ext-camera/
├── LICENSE                     # MIT License (worxbend)
├── SECURITY.md                 # Vulnerability reporting & security invariants
├── go.work                     # Multi-module Go workspace (protocol, backend, edge)
├── justfile                    # Unified dev, lint, test, arm64 build & deploy recipes
├── docs/
│   ├── ARCHITECTURE.md         # This architecture specification
│   ├── ROADMAP.md              # Phased implementation plan & acceptance criteria
│   └── OCI_SETUP.md            # Bucket, Instance Principal IAM Policy & firewall runbook
├── pkg/
│   └── protocol/               # Shared Go module: WSS envelopes, commands, telemetry, MediaMTX auth DTOs
├── apps/
│   ├── edge/                   # Raspberry Pi Zero 2 W Go daemon (a1cam-edge)
│   ├── backend/                # OCI ARM64 Go control-plane, MediaStore & API server (a1cam-backend)
│   └── web/                    # SolidJS v2 + TypeScript + Vite + Tailwind CSS v4 SPA (pnpm)
├── deploy/
│   ├── oci/                    # Docker Compose stack, Caddyfile, mediamtx.yml, Dockerfiles, .env.example
│   └── pi/                     # systemd unit, edge.yaml.example, idempotent install script
└── .github/
    └── workflows/
        └── ci.yml              # Go tests/vet/arm64 builds, WebUI typecheck/build, Compose validation
```

---

## 4. Key Runtime Flows

### 4.1 On-Demand Stream Wake-Up & Dynamic MediaMTX Auth

```mermaid
sequenceDiagram
    participant U as Owner Browser
    participant B as OCI Go Backend
    participant E as Pi Edge Agent
    participant M as MediaMTX

    U->>B: POST /api/v1/cameras/{id}/watch (Session Cookie)
    B->>B: Increment viewer refcount & cancel idle timer
    alt Stream not currently active
        B->>B: Mint short-lived SRT publish token + AES passphrase
        B->>E: WSS Command: start_stream (profile, srt_url, token, passphrase)
        E->>E: Launch rpicam-vid --codec h264 --inline | ffmpeg -c:v copy -> SRT
        E->>M: SRT Publish (streamid=publish:cam_{id}:edge:{token})
        M->>B: POST /internal/mediamtx/auth (action=publish)
        B-->>M: 200 OK (token valid & bound to cam_{id})
        E->>B: WSS Event: stream_state=live
    end
    B->>B: Mint short-lived playback token for cam_{id}
    B-->>U: 200 OK { whep_url, hls_url, playback_token }
    U->>M: POST /whep/cam_{id} (Bearer playback_token)
    M->>B: POST /internal/mediamtx/auth (action=read)
    B-->>M: 200 OK
    M-->>U: SDP Answer + WebRTC H.264 stream

    Note over U,B: When last viewer disconnects (and 24/7 mode is off):
    B->>B: Wait idle grace timeout (default 60s)
    B->>E: WSS Command: stop_stream
    E->>E: Stop rpicam-vid/ffmpeg cleanly -> Pi returns to idle thermals
```

### 4.2 Single-CSI-Owner Rule & Oracle Object Storage Pipeline

Raspberry Pi `libcamera` enforces **exclusive single-process ownership** of the CSI camera sensor, while **Oracle Object Storage Always Free** caps usage at **20 GB** and **50,000 API requests/month**. Our pipeline respects both constraints:

1. **Camera idle (not streaming):**
   - For manual snapshots or automatic print timelapse ticks (triggered by Bambu A1 mini `layer_num` increments or a fallback interval), `a1cam-edge` invokes `rpicam-still` for a single JPEG frame and uploads it via `POST /agent/v1/frames`.
   - If a viewer requests live video while a still capture is mid-flight, the edge CSI mutex finishes the ~300 ms capture cleanly before starting `rpicam-vid`.
2. **Camera actively streaming (`rpicam-vid` owns CSI):**
   - `a1cam-edge` **never** opens the CSI device a second time.
   - Instead, `a1cam-backend` extracts a frame directly from MediaMTX's internal RTSP path (`rtsp://mediamtx:8554/cam_{id}`) via `ffmpeg -vframes 1`.
3. **Ephemeral staging → Oracle Object Storage upload:**
   - **Manual snapshots:** Uploaded directly to Oracle Object Storage (`cameras/<slug>/snapshots/YYYY/MM/<id>.jpg`) + thumbnail.
   - **Print timelapses:** Raw per-layer JPEGs are written to the OCI VM's local staging directory (`/data/staging/timelapses/<job_id>/`). When the print finishes, `a1cam-backend` runs `ffmpeg` to assemble the final H.264 MP4 + poster JPEG, uploads those **2 objects** (`cameras/<slug>/timelapses/YYYY/MM/<job_id>.mp4` + `.jpg`) to Oracle Object Storage, records metadata in SQLite, and deletes the local staged JPEGs immediately.
   - **H.264 clip recordings:** MediaMTX writes fMP4 segments to `/data/staging/recordings/<path>/...`. On segment completion (`runOnRecordSegmentComplete` or backend watcher), `a1cam-backend` generates a thumbnail, uploads the MP4 + thumbnail to `cameras/<slug>/recordings/YYYY/MM/<id>.mp4`, inserts into SQLite, and deletes the staged local segment.
4. **Same-origin playback & FIFO quota:**
   - WebUI requests `GET /api/v1/media/{id}/file` (authenticated by session cookie). `a1cam-backend` forwards HTTP `Range` headers directly to Oracle Object Storage `GetObject` and streams the response with `Accept-Ranges: bytes` and `Cache-Control: private, max-age=300`.
   - After each upload, the quota worker checks total tracked `size_bytes` in `media_items`; if above `A1CAM_STORAGE_QUOTA_GB` (default `18` GB), oldest non-pinned items are deleted from Oracle Object Storage and SQLite in FIFO order.
   - Optional daily scheduled job creates a consistent SQLite backup (`VACUUM INTO`), compresses it with `zstd`, uploads to `backups/sqlite/a1cam-YYYY-MM-DD.db.zst`, and retains the last N backups.

### 4.3 Bambu Lab A1 Mini Read-Only LAN MQTT

- Configured per camera in `/etc/a1cam/edge.yaml` (optional): `printer.host`, `printer.port` (`8883`), `printer.serial`, `printer.access_code`.
- `a1cam-edge` connects over TLS to `mqtts://<printer.host>:8883` (`username: bblp`, `password: <access_code>`) and subscribes **only** to `device/<serial>/report`.
- Strictly **no publish calls** to `device/<serial>/request` are implemented or permitted.
- Normalized state (`gcode_state`, `mc_percent`, `layer_num`, `total_layer_num`, `nozzle_temper`, `bed_temper`, `mc_remaining_time`, `subtask_name`) is throttled and forwarded over WSS to OCI.

### 4.4 Thermal & Hardware Safety on Pi Zero 2 W

- Default live profile: **1080p @ 15 fps (~2.2 Mbps)**, with selectable presets (**720p @ 24 fps**, **480p @ 15 fps**).
- `a1cam-edge` polls `/sys/class/thermal/thermal_zone0/temp`, `vcgencmd get_throttled`, Wi-Fi RSSI, loadavg, and RAM every 5 seconds.
- Soft warning alert (`>= 72 °C`) and hard thermal protection (`>= 82 °C`, step-down or pause).
- `systemd` runs with `WatchdogSec=30s`, `MemoryMax=192M`, and `Restart=always`.

---

## 5. Security Architecture

1. **Owner WebUI Auth:** Argon2id password hashed at first-run bootstrap; opaque 256-bit session token (SHA-256 hashed in SQLite) sent via `HttpOnly`, `Secure`, `SameSite=Lax` cookie + Origin/Fetch-Metadata CSRF checks.
2. **Per-Camera Enrollment:** One-time displayable bearer token (`a1cam_<random>`), SHA-256 hashed in SQLite, rotatable/revocable per camera.
3. **MediaMTX Zero-Trust Webhook:** All `publish` and `read` requests validated by `http://backend:8080/internal/mediamtx/auth` (private Docker network only).
4. **Keyless Cloud Storage:** `apps/backend` uses **OCI Instance Principals** (`auth.InstancePrincipalConfigurationProvider()`) scoped by Dynamic Group + IAM Policy to a single private bucket (`a1cam-media`). No static OCI credentials are stored on disk.
5. **Network Perimeter (OCI):** Expose only `80/tcp`, `443/tcp+udp`, `8189/udp`, and `8890/udp` (see [docs/OCI_SETUP.md](OCI_SETUP.md)).

---

## 6. SQLite Schema Overview (WAL Mode)

Core tables managed via embedded SQL migrations in `apps/backend/internal/store`:
- `users` — owner credentials (`id`, `username`, `password_hash`, `created_at`)
- `sessions` — active browser sessions (`token_hash`, `user_id`, `expires_at`, `created_at`)
- `cameras` — registered cameras (`id`, `slug`, `name`, `token_hash`, `mode`, `profile_json`, `rotation_deg`, `hflip`, `vflip`, `timelapse_config_json`, `last_seen_at`, `created_at`)
- `media_items` — snapshots, recorded H.264 clips, and assembled timelapses (`id`, `camera_id`, `kind`, `title`, `object_key`, `thumb_key`, `content_type`, `size_bytes`, `duration_sec`, `pinned`, `meta_json`, `created_at`)
- `alert_channels` — Telegram / Discord / generic webhook targets (`id`, `kind`, `name`, `config_json`, `enabled`)
- `alert_rules` & `alert_events` — cooldown-throttled alert history

---

## 7. API & Realtime Contract Surface

- **Auth:** `POST /api/v1/auth/login`, `POST /api/v1/auth/logout`, `GET /api/v1/auth/me`
- **Cameras & Streaming:**
  - `GET/POST /api/v1/cameras`, `GET/PATCH/DELETE /api/v1/cameras/{id}`, `POST /api/v1/cameras/{id}/rotate-token`
  - `POST /api/v1/cameras/{id}/watch`
  - `POST /api/v1/cameras/{id}/controls`
  - `POST /api/v1/cameras/{id}/snapshot`
  - `POST /api/v1/cameras/{id}/recording/start|stop`
- **Media Gallery (backed by Oracle Object Storage):**
  - `GET /api/v1/media` (filter by camera, kind, pinned; includes current quota usage)
  - `GET /api/v1/media/{id}/file` & `GET /api/v1/media/{id}/thumb` (same-origin HTTP Range proxy to OCI `GetObject`)
  - `PATCH /api/v1/media/{id}` (pin/unpin, rename)
  - `DELETE /api/v1/media/{id}` (deletes from Oracle Object Storage + SQLite)
- **Alerts:** `GET/POST/PATCH/DELETE /api/v1/alerts/channels`, `POST /api/v1/alerts/channels/{id}/test`
- **Browser Realtime Stream:** `GET /ws/v1/events`
- **Edge Agent Uplink:** `GET /agent/v1/ws`, `POST /agent/v1/frames`
- **Internal Hooks (Docker-network only):** `POST /internal/mediamtx/auth`, `POST /internal/mediamtx/record-complete`
