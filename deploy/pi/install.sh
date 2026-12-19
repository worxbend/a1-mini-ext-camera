#!/usr/bin/env bash
set -euo pipefail

# Idempotent installer/updater for a1cam-edge on Raspberry Pi Zero 2 W (64-bit Raspberry Pi OS Lite).
# Usage: sudo ./install.sh [path-to-a1cam-edge-arm64-binary]

BINARY_SRC="${1:-./a1cam-edge-linux-arm64}"
SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
INSTALL_BIN="/usr/local/bin/a1cam-edge"
CONFIG_DIR="/etc/a1cam"
CONFIG_FILE="${CONFIG_DIR}/edge.yaml"
SERVICE_DST="/etc/systemd/system/a1cam-edge.service"

if [[ "$(id -u)" -ne 0 ]]; then
  echo "error: run as root (e.g. sudo $0)" >&2
  exit 1
fi

ARCH="$(uname -m)"
if [[ "${ARCH}" != "aarch64" ]]; then
  echo "error: expected 64-bit arm64 (aarch64), detected ${ARCH}" >&2
  exit 1
fi

if [[ ! -f "${BINARY_SRC}" ]]; then
  echo "error: binary not found at ${BINARY_SRC}" >&2
  exit 1
fi

echo "==> Installing system dependencies (rpicam-apps-lite, ffmpeg)"
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y --no-install-recommends ffmpeg ca-certificates
if ! command -v rpicam-vid >/dev/null 2>&1; then
  apt-get install -y --no-install-recommends rpicam-apps-lite
fi

echo "==> Ensuring dedicated a1cam service user"
if ! id -u a1cam >/dev/null 2>&1; then
  useradd --system --no-create-home --shell /usr/sbin/nologin --groups video,render a1cam
else
  usermod -aG video,render a1cam
fi

echo "==> Installing binary to ${INSTALL_BIN}"
install -m 0755 "${BINARY_SRC}" "${INSTALL_BIN}.new"
mv -f "${INSTALL_BIN}.new" "${INSTALL_BIN}"

echo "==> Preparing configuration directory ${CONFIG_DIR}"
install -d -m 0750 -o root -g a1cam "${CONFIG_DIR}"
if [[ ! -f "${CONFIG_FILE}" ]]; then
  install -m 0640 -o root -g a1cam "${SCRIPT_DIR}/edge.yaml.example" "${CONFIG_FILE}"
  echo "Created starter config at ${CONFIG_FILE}."
  echo "Edit ${CONFIG_FILE} with your OCI domain, camera bearer token, and optional Bambu A1 mini LAN MQTT details, then run:"
  echo "  sudo a1cam-edge -config ${CONFIG_FILE} -check-config && sudo systemctl enable --now a1cam-edge"
  exit 0
fi

echo "==> Installing systemd unit ${SERVICE_DST}"
install -m 0644 "${SCRIPT_DIR}/a1cam-edge.service" "${SERVICE_DST}"
systemctl daemon-reload

echo "==> Validating ${CONFIG_FILE}"
"${INSTALL_BIN}" -config "${CONFIG_FILE}" -check-config

echo "==> Enabling and restarting a1cam-edge.service"
systemctl enable a1cam-edge.service
systemctl restart a1cam-edge.service
systemctl status --no-pager a1cam-edge.service
