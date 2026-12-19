# AGENTS.md — `a1-mini-ext-camera`

## Repository Overview

Public MIT-licensed multi-module Go + SolidJS v2 monorepo (`github.com/worxbend/a1-mini-ext-camera`) for the Bambu Lab A1 mini external Pi Zero 2 W camera streaming platform.

- `go.work` connects:
  - `pkg/protocol` (`github.com/worxbend/a1-mini-ext-camera/pkg/protocol`) — shared wire contracts (zero external dependencies)
  - `apps/backend` (`github.com/worxbend/a1-mini-ext-camera/apps/backend`) — OCI ARM64 control-plane server (SQLite WAL, MediaMTX auth webhook, WSS hub, Oracle Object Storage `MediaStore`, Range media proxy, timelapse manager, alerts)
  - `apps/edge` (`github.com/worxbend/a1-mini-ext-camera/apps/edge`) — Raspberry Pi Zero 2 W edge daemon (CSI camera supervisor, `rpicam-vid | ffmpeg` SRT push, read-only Bambu LAN MQTT, Pi metrics)
- `apps/web` — SolidJS v2 (`solid-js@^2`, `@solidjs/web@^2`, `@solidjs/vite-plugin@^3`) + TypeScript + Vite + Tailwind CSS v4 (`pnpm`), served statically by Caddy.
- `deploy/oci` — Docker Compose stack (Caddy + MediaMTX + Go backend with OCI Instance Principal storage).
- `deploy/pi` — Raspberry Pi OS Lite 64-bit systemd unit, config template, and install script.

## Non-Negotiable Architectural Invariants

1. **Single CSI owner on Pi Zero 2 W:** Never invoke `rpicam-still` while `rpicam-vid` holds the CSI camera. Idle snapshots come from Pi `rpicam-still`; active-stream snapshots/timelapse frames are extracted on OCI from MediaMTX via `ffmpeg`.
2. **Read-only Bambu MQTT:** `apps/edge` only subscribes to `device/<serial>/report` on LAN port 8883. Never publish printer control commands.
3. **CGO-free `linux/arm64` Go builds:** Keep `CGO_ENABLED=0 GOOS=linux GOARCH=arm64` working for both `apps/edge` and `apps/backend` (use pure-Go SQLite drivers).
4. **Zero static MediaMTX or OCI secrets:** MediaMTX publish/read auth flows exclusively through `/internal/mediamtx/auth` (private Docker network); OCI Object Storage defaults to keyless Instance Principals on OCI VMs (with a `local` driver for dev).
5. **OCI Always Free stewardship (20 GB / 50k req/mo):** Stage raw timelapse JPEGs and in-flight MediaMTX segments locally, upload only final artifacts to Oracle Object Storage, delete staged files immediately, serve media via same-origin HTTP Range proxy (no PAR spam), and enforce the configurable FIFO byte quota (default 18 GB, respecting pinned items).
6. **Public repo hygiene:** Never commit credentials, private IPs/domains, OCIDs, or access codes.

## Common Commands

- `just check` — Run full verification (Go vet/race tests, `linux/arm64` cross-builds, WebUI typecheck/build, Compose & Pi config checks).
- `just test-go` — Run Go unit tests with `-race` across all workspace modules.
- `just build-arm64` — Cross-compile static `linux/arm64` binaries into `dist/`.
- `just check-web` — Typecheck and production-build `apps/web`.
