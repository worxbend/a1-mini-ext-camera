#!/usr/bin/env bash
set -euo pipefail

# Idempotent installer/updater for a1cam-edge on Raspberry Pi Zero 2 W (64-bit Raspberry Pi OS Lite).
# Usage: sudo ./install.sh [path-to-a1cam-edge-arm64-binary]
# Optional env:
#   A1CAM_SHA256=<expected-sha256-hex>  Verify binary checksum before installation.
#   (If unset and SHA256SUMS.txt exists next to the binary or script, matching entry is verified.)

BINARY_SRC="${1:-./a1cam-edge-linux-arm64}"
SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
INSTALL_BIN="/usr/local/bin/a1cam-edge"
STAGED_BIN="${INSTALL_BIN}.new"
CONFIG_DIR="/etc/a1cam"
CONFIG_FILE="${CONFIG_DIR}/edge.yaml"
ENV_FILE="${CONFIG_DIR}/edge.env"
SERVICE_SRC="${SCRIPT_DIR}/a1cam-edge.service"
CONFIG_EXAMPLE="${SCRIPT_DIR}/edge.yaml.example"
SERVICE_DST="/etc/systemd/system/a1cam-edge.service"

cleanup() {
  rm -f "${STAGED_BIN}"
}
trap cleanup EXIT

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

for companion in "${SERVICE_SRC}" "${CONFIG_EXAMPLE}"; do
  if [[ ! -f "${companion}" ]]; then
    echo "error: required companion file missing: ${companion}" >&2
    exit 1
  fi
done

verify_sha256() {
  local expected=""
  local bin_name
  local bin_dir
  bin_name="$(basename -- "${BINARY_SRC}")"
  bin_dir="$(cd -- "$(dirname -- "${BINARY_SRC}")" && pwd)"

  if [[ -n "${A1CAM_SHA256:-}" ]]; then
    if [[ ! "${A1CAM_SHA256}" =~ ^[0-9a-fA-F]{64}$ ]]; then
      echo "error: A1CAM_SHA256 must be a 64-character hexadecimal SHA-256 digest" >&2
      exit 1
    fi
    expected="${A1CAM_SHA256}"
  else
    local sums_file=""
    if [[ -f "${bin_dir}/SHA256SUMS.txt" ]]; then
      sums_file="${bin_dir}/SHA256SUMS.txt"
    elif [[ -f "${SCRIPT_DIR}/SHA256SUMS.txt" ]]; then
      sums_file="${SCRIPT_DIR}/SHA256SUMS.txt"
    fi
    if [[ -n "${sums_file}" ]]; then
      expected="$(awk -v name="${bin_name}" '
        {
          sub(/\r$/, "")
          if ($0 ~ /^[[:space:]]*($|#)/) next
          file = $2
          sub(/^\*/, "", file)
          sub(/^\.\//, "", file)
          if (file == name) {
            print $1
            exit
          }
        }
      ' "${sums_file}")"
      if [[ -z "${expected}" ]]; then
        echo "error: ${sums_file} exists but has no matching entry for ${bin_name}" >&2
        exit 1
      fi
      if [[ ! "${expected}" =~ ^[0-9a-fA-F]{64}$ ]]; then
        echo "error: invalid SHA-256 digest for ${bin_name} in ${sums_file}" >&2
        exit 1
      fi
    fi
  fi

  if [[ -n "${expected}" ]]; then
    echo "==> Verifying SHA-256 checksum of ${BINARY_SRC}"
    local actual
    actual="$(sha256sum -- "${BINARY_SRC}" | awk '{ print $1 }')"
    if [[ "${actual,,}" != "${expected,,}" ]]; then
      echo "error: SHA-256 mismatch for ${BINARY_SRC} (expected ${expected}, got ${actual})" >&2
      exit 1
    fi
  fi
}

run_check_config() {
  (
    if [[ -f "${ENV_FILE}" ]]; then
      local line key val
      while IFS= read -r line || [[ -n "${line}" ]]; do
        line="${line%$'\r'}"
        if [[ "${line}" =~ ^[[:space:]]*($|#|;) ]]; then
          continue
        fi
        if [[ "${line}" =~ ^[[:space:]]*(A1CAM_[A-Za-z0-9_]+)[[:space:]]*=(.*)$ ]]; then
          key="${BASH_REMATCH[1]}"
          val="${BASH_REMATCH[2]}"
          val="${val#"${val%%[![:space:]]*}"}"
          val="${val%"${val##*[![:space:]]}"}"
          if [[ "${#val}" -ge 2 ]]; then
            if [[ "${val:0:1}" == '"' && "${val: -1}" == '"' ]]; then
              val="${val:1:${#val}-2}"
            elif [[ "${val:0:1}" == "'" && "${val: -1}" == "'" ]]; then
              val="${val:1:${#val}-2}"
            fi
          fi
          export "${key}=${val}"
        fi
      done < "${ENV_FILE}"
    fi
    exec "${STAGED_BIN}" -config "${CONFIG_FILE}" -check-config
  )
}

verify_sha256

echo "==> Installing system dependencies (rpicam-apps-lite, ffmpeg)"
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y --no-install-recommends ffmpeg ca-certificates
if ! command -v rpicam-vid >/dev/null 2>&1 || ! command -v rpicam-still >/dev/null 2>&1; then
  apt-get install -y --no-install-recommends rpicam-apps-lite
fi

echo "==> Ensuring dedicated a1cam service user and group"
if ! id -u a1cam >/dev/null 2>&1; then
  useradd --system --user-group --no-create-home --shell /usr/sbin/nologin --groups video,render a1cam
else
  if ! getent group a1cam >/dev/null 2>&1; then
    groupadd --system a1cam
    usermod -g a1cam a1cam
  fi
  usermod -aG video,render a1cam
fi

echo "==> Preparing configuration directory ${CONFIG_DIR}"
install -d -m 0750 -o root -g a1cam "${CONFIG_DIR}"
CONFIG_CREATED=0
if [[ ! -f "${CONFIG_FILE}" ]]; then
  install -m 0640 -o root -g a1cam "${CONFIG_EXAMPLE}" "${CONFIG_FILE}"
  CONFIG_CREATED=1
else
  chown root:a1cam "${CONFIG_FILE}"
  chmod 0640 "${CONFIG_FILE}"
fi
if [[ -f "${ENV_FILE}" ]]; then
  chown root:a1cam "${ENV_FILE}"
  chmod 0640 "${ENV_FILE}"
fi

echo "==> Staging and validating binary before atomic install"
install -m 0755 "${BINARY_SRC}" "${STAGED_BIN}"
"${STAGED_BIN}" -version
if [[ "${CONFIG_CREATED}" -eq 0 ]]; then
  echo "==> Validating ${CONFIG_FILE} with staged binary"
  run_check_config
fi

echo "==> Installing binary atomically to ${INSTALL_BIN}"
mv -f "${STAGED_BIN}" "${INSTALL_BIN}"

echo "==> Installing systemd unit ${SERVICE_DST}"
install -m 0644 "${SERVICE_SRC}" "${SERVICE_DST}"
systemctl daemon-reload

if [[ "${CONFIG_CREATED}" -eq 1 ]]; then
  echo "Created starter config at ${CONFIG_FILE}."
  echo "Edit ${CONFIG_FILE} with your OCI domain, camera bearer token, and optional Bambu A1 mini LAN MQTT details, then run:"
  echo "  sudo a1cam-edge -config ${CONFIG_FILE} -check-config && sudo systemctl enable --now a1cam-edge"
  exit 0
fi

echo "==> Enabling and restarting a1cam-edge.service"
systemctl enable a1cam-edge.service
systemctl restart a1cam-edge.service
systemctl status --no-pager a1cam-edge.service
