# Security Policy

## Reporting a Vulnerability

If you discover a security vulnerability in `worxbend/a1-mini-ext-camera`, please **do not** open a public GitHub issue with exploit details.

Instead, report it privately via GitHub Security Advisories for the `worxbend/a1-mini-ext-camera` repository (or contact the repository maintainers privately) with:
- Affected component (`apps/backend`, `apps/edge`, `apps/web`, `deploy/oci`, or `deploy/pi`)
- Reproduction steps or proof of concept
- Potential impact

## Security Invariants

- **Never commit real credentials, bearer tokens, Bambu LAN access codes, or OCI private keys.** Use `deploy/oci/.env.example` and `deploy/pi/edge.yaml.example` only as templates.
- **Fail-closed MediaMTX auth:** `/internal/mediamtx/auth` stays on the private Docker network and must reject any unrecognized or expired token.
- **Keyless OCI storage:** Production OCI deployments should use **OCI Instance Principals** scoped to a single private bucket rather than long-lived static API keys.
- **Read-only printer MQTT:** `apps/edge` only subscribes to `device/<serial>/report` and never publishes printer control commands.
