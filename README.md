# a1-mini-ext-camera

Self-hosted external camera streaming, telemetry, and timelapse platform for a **Bambu Lab A1 mini** running a **Raspberry Pi Zero 2 W** inside the passively cooled [A1Mini-PiZero-Cam](https://github.com/w0rxbend/FreeCAD-Projects/tree/main/A1Mini-PiZero-Cam) enclosure, backed by **MediaMTX + Go + SolidJS v2 + Oracle Object Storage** on a public **OCI ARM64 VM**.

## Complete Beginner-to-Live-Stream Book

New here? Read the full step-by-step **Raspberry Pi / *For Dummies*–style handbook**:
👉 **[Building Your Bambu Lab A1 Mini Pi Zero 2 W Camera (`docs/book/`)](docs/book/README.md)** — covers 3D printing & hardware assembly, flashing 64-bit Raspberry Pi OS Lite, setting up free Oracle Cloud ARM64 + Object Storage, deploying the server, installing `a1cam-edge`, connecting Bambu A1 mini read-only MQTT, timelapses, alerts, and troubleshooting.

## Architecture at a Glance

- **Edge (`apps/edge`)**: Static `linux/arm64` Go daemon on Raspberry Pi Zero 2 W (`systemd` + watchdog). Keeps an outbound WSS control/telemetry channel to OCI, pushes encrypted **SRT** H.264 video (`rpicam-vid | ffmpeg`) on demand (or 24/7), grabs idle timelapse frames (`rpicam-still`), and subscribes strictly read-only to local **Bambu Lab A1 mini LAN MQTT**.
- **Backend (`apps/backend`)**: Go control plane on OCI ARM64 alongside **MediaMTX** (`v1.22.1`) and **Caddy** (auto-HTTPS). Handles Argon2id owner auth, per-camera bearer tokens, MediaMTX `authHTTPAddress` webhook, viewer ref-counted wake-up, SQLite WAL metadata, **Oracle Object Storage** media persistence via keyless **Instance Principals** (with local-disk dev adapter), same-origin HTTP Range playback proxy, hybrid `ffmpeg` timelapses, 18 GB FIFO quota pruning, and Telegram/Discord/webhook alerts.
- **Protocol (`pkg/protocol`)**: Shared Go wire types for WSS envelopes, stream profiles, Pi telemetry, Bambu printer state, and MediaMTX auth hooks.
- **WebUI (`apps/web`)**: **SolidJS v2** + TypeScript + Vite + Tailwind CSS v4 SPA served statically by Caddy, featuring WebRTC (WHEP) playback with LL-HLS fallback, multi-camera switching, live Pi & A1 mini HUD overlays, remote camera controls, and a media gallery.

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md), [docs/ROADMAP.md](docs/ROADMAP.md), and [docs/OCI_SETUP.md](docs/OCI_SETUP.md) for the complete design, phased plan, and OCI Object Storage / firewall setup.

## Quick Start (Local Development)

Prerequisites: Go 1.26+, Node 22+ & `pnpm`, `just`, Docker (optional for OCI stack).

```bash
# Run all checks (Go vet/race tests, arm64 cross-builds, WebUI typecheck/build, Compose & Pi validation)
just check

# Run backend locally (defaults to local disk MediaStore in dev)
just dev-backend

# Run edge agent locally (with sample config)
just dev-edge

# Run SolidJS v2 WebUI dev server (proxies /api, /ws, /whep, /hls)
just dev-web
```

## Build & Deploy Targets

```bash
# Cross-compile static linux/arm64 binaries for Pi Zero 2 W and OCI
just build-arm64

# Validate OCI Docker Compose configuration
just compose-check
```

## License

[MIT](LICENSE)
