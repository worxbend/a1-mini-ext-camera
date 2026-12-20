# Chapter 7: Everyday Use, Backups & The Dummies Troubleshooting Cheat Sheet

> *"Keep this chapter bookmarked — it's your day-to-day owner's manual and emergency fix-it guide."*

---

## Part A — Everyday Pro Tips & Shortcuts

### Keyboard Shortcuts on Live Monitor
When watching your camera on a laptop or desktop:
| Key | Action |
|---|---|
| **`S`** | Take an instant **Snapshot** (saved to Oracle Object Storage & downloaded) |
| **`R`** | Start / Stop **Record Clip** |
| **`H`** | Toggle the Pi & Bambu **Telemetry HUD** overlay |
| **`F`** | Toggle **Fullscreen** video |

### On-Demand vs. 24/7 Mode
- **On-Demand (Default):** The Pi sleeps at ~40–45 °C with zero video upload until you open the WebUI (or start recording). Sixty seconds after the last browser tab closes, the Pi stops `rpicam-vid` automatically.
- **24/7 On:** Click **On-Demand** in the toolbar to switch to **24/7 On** when you want instant zero-wake-up viewing all day (keep an eye on the Pi °C badge in warm rooms!).

### Checking WebRTC Connection Health ("Stats for Nerds")
Click the **Stats** pill in the video toolbar to see live WebRTC diagnostics directly from your browser (`RTCPeerConnection.getStats()`): decoded resolution, live FPS, bitrate, round-trip latency (RTT ms), and packet loss. If a restrictive corporate/hotel Wi-Fi blocks UDP `8189`, the player automatically falls back to ICE-TCP and then **LL-HLS** over HTTPS `443` within 5 seconds!

### Install as a Native-Like Phone App (PWA)
Because the WebUI includes a dark-mode Web App Manifest:
- **iPhone (Safari):** Open `https://cam.yourdomain.com` → tap **Share** → **Add to Home Screen**.
- **Android (Chrome):** Open `https://cam.yourdomain.com` → tap **⋮ Menu** → **Install app** / **Add to Home screen**.

Now checking on a print is literally one tap from your phone's home screen!

### Pinning Favorite Timelapses & Clips
Your OCI backend enforces an **18 GB FIFO (First-In, First-Out) quota** so you never exceed Oracle's 20 GB Always Free ceiling. When storage fills up, oldest items are pruned automatically — **except pinned items!**
- Click **Pin** on any epic timelapse or snapshot in **Media Gallery** and the pruner will never touch it.

### Adding a Second Camera (Multi-Camera Grid View!)
Got another Pi Zero 2 W watching a second printer or filament drybox?
1. Click **`+ Camera`** in the WebUI header to enroll it and generate a fresh `a1cam_...` token.
2. Repeat Chapter 5 on the second Pi.
3. Once ≥2 cameras are enrolled, toggle **Grid View** in the header to watch multiple cameras at once!

### Changing Your Owner Password
Click your username/account controls in the header → **Change Password**. Updating your password immediately invalidates all other browser sessions everywhere.

---

## Part B — Updating & Backing Up Your System

### Updating the OCI Server (2 Commands!)
SSH into your OCI ARM64 VM:
```bash
cd /opt/a1-mini-ext-camera
git pull origin main
cd deploy/oci && docker compose up -d --build
```
Your SQLite database (`a1cam_data` volume), Let's Encrypt certs (`caddy_data`), and Oracle Object Storage bucket stay 100% intact!

### Updating the Pi Zero 2 W Agent (Atomic & Safe!)
Copy the newer `a1cam-edge-linux-arm64` binary (and `SHA256SUMS.txt` if from a release) onto your Pi, then re-run `install.sh`:
```bash
cd ~/a1cam-install
sudo ./install.sh ./a1cam-edge-linux-arm64
```
`install.sh` validates the new binary against your existing `/etc/a1cam/edge.yaml` *before* swapping `/usr/local/bin/a1cam-edge`, so a bad binary never breaks a working camera!

### Backing Up & Restoring Your SQLite Database
With `A1CAM_BACKUP_ENABLED=true` in `deploy/oci/.env`, the backend automatically runs a consistent `VACUUM INTO`, compresses the DB with `zstd`, and uploads `backups/sqlite/a1cam-YYYY-MM-DD.db.zst` to your private Oracle Object Storage bucket every day (retaining the last `14` days). You can also click **Backup DB Now** anytime in **Media Gallery**.

To restore a downloaded `.db.zst` backup onto a fresh OCI VM:
```bash
cd /opt/a1-mini-ext-camera/deploy/oci
docker compose stop backend
docker compose run --rm -v "$(pwd)/a1cam-2026-12-20.db.zst:/tmp/backup.db.zst:ro" \
  backend -restore-backup /tmp/backup.db.zst
docker compose up -d backend
```

---

## Part C — The Dummies Troubleshooting Cheat Sheet

Not seeing live video yet? Follow this 30-second first-aid flowchart before diving into the table:

```mermaid
flowchart TD
    Start["No video on screen?"] --> Web{"Does https://cam.yourdomain.com<br/>load with a green padlock?"}
    Web -- "No" --> FixWeb["Check DNS A record &<br/>open port 80/443 in OCI + iptables"]
    Web -- "Yes" --> Dot{"Is camera dot<br/>GREEN (Online)?"}
    Dot -- "No (Offline)" --> FixEdge["On Pi: sudo journalctl -u a1cam-edge -n 30<br/>Check 2.4 GHz Wi-Fi & bearer token"]
    Dot -- "Yes (Online)" --> Cam{"Does rpicam-hello<br/>list your M12 camera?"}
    Cam -- "No" --> FixCSI["Check FFC ribbon contacts &<br/>dtoverlay=ov5647 / imx219"]
    Cam -- "Yes" --> Ports["Check ports 8890/udp & 8189/udp+tcp<br/>in BOTH OCI Security List & Ubuntu iptables<br/>(and Cloudflare gray cloud!)"]
```

Something acting weird? Find your exact symptom below:

| Symptom | Most Likely Cause | Exact Fix |
|---|---|---|
| **Pi never joins Wi-Fi on first boot** | Entered a **5 GHz-only** Wi-Fi network, wrong Wi-Fi country code, or typo in SSID/password | Remember Pi Zero 2 W is **2.4 GHz only**! Re-flash with Raspberry Pi Imager (Chapter 2) using your 2.4 GHz SSID and 2-letter country code. |
| **`rpicam-hello --list-cameras` says "No cameras available"** | Generic M12 sensor needs explicit `dtoverlay`, OR FFC ribbon is upside-down / loose | First try `camera_auto_detect=0` + `dtoverlay=ov5647` (or `imx219`) in `/boot/firmware/config.txt` and reboot (Step 2.6). Still empty? Unplug power and re-seat both ribbon ends with **silver contacts facing the green PCBs** (Step 1.6). |
| **WebUI shows "Camera Edge Agent Offline"** | Bad bearer token, wrong `backend.url`, or Pi can't reach OCI `:443` | On Pi, run `sudo journalctl -u a1cam-edge -n 40 --no-pager`. Look for `401` (rotate token in WebUI and update `/etc/a1cam/edge.yaml`) or DNS/TLS errors. |
| **Camera is Online, but video spins on "Connecting..." or always uses `ll-hls`** | OCI's Ubuntu host **`iptables`** or OCI VCN Security List is blocking `8890/udp` (SRT) or `8189/udp+tcp` (WebRTC), OR Cloudflare orange proxy is enabled | Check Step 3.5! Run `sudo iptables -L INPUT -n --line-numbers` on OCI and confirm ports `80`, `443`, `8189`, `8890` appear **above** any `REJECT` line. On Cloudflare, switch DNS to **DNS-only (gray cloud)**. |
| **Browser shows HTTPS / SSL certificate error** | DNS `A` record hasn't propagated yet, or port `80/tcp` is blocked | Check `docker compose logs caddy` on OCI. Confirm `ping cam.yourdomain.com` returns your OCI IP and port `80/tcp` is open in BOTH OCI Security List and `iptables`. |
| **Snapshots fail with 403 / 404 or "storage" error** | OCI Dynamic Group OCID typo or IAM Policy compartment/bucket name mismatch | Check `docker compose logs backend` on OCI. Verify Step 3.4: exact Instance OCID in `a1cam-oci-vm`, exact compartment & bucket name `a1cam-media` in `a1cam-media-policy`, and `A1CAM_OCI_NAMESPACE` / `A1CAM_OCI_REGION` in `.env`. |
| **Red `UNDERVOLT` badge in HUD** | Weak phone charger or overly thin/long Micro-USB cable | Swap to a genuine **5V 2.5A** power supply and a thicker 20–22 AWG Micro-USB cable. Under-voltage causes Wi-Fi dropouts and camera resets! |
| **Pi CPU temperature climbs above 72 °C** | Ambient room heat + continuous `1080p15` in 24/7 mode | Make sure the front louver slots and rear chimney vents aren't blocked; use **On-Demand** mode; or switch to `720p24` / `480p15` in **Controls**. Above `82 °C`, `a1cam-edge` automatically steps down to `480p15` to protect the Pi! |
| **Bambu A1 mini HUD never appears** | A1 mini IP changed (no DHCP reservation), wrong 8-char LAN access code, or `printer.enabled` still `false` | Check `sudo journalctl -u a1cam-edge | grep -i bambu` on the Pi. Confirm the IP & Access Code on the A1 mini touchscreen and verify the Pi can reach it: `nc -zv <PRINTER_IP> 8883`. |

---

## Appendix: Pocket Quick-Reference Card

### Essential Raspberry Pi Commands (`ssh pi@a1cam.local`)
```bash
sudo systemctl status a1cam-edge                     # Check daemon status
sudo systemctl restart a1cam-edge                    # Apply /etc/a1cam/edge.yaml edits
sudo journalctl -u a1cam-edge -f                     # Live edge logs
sudo a1cam-edge -config /etc/a1cam/edge.yaml -check-config   # Validate config & binaries
vcgencmd measure_temp && vcgencmd get_throttled      # Instant CPU temp & power check
rpicam-hello --list-cameras                          # Verify CSI camera detection
```

### Essential OCI Server Commands (`ssh ubuntu@<OCI_IP>`)
```bash
cd /opt/a1-mini-ext-camera/deploy/oci
docker compose ps                                    # Container status & health
docker compose logs -f backend                       # Backend API & OCI storage logs
docker compose logs -f mediamtx                      # SRT / WebRTC / LL-HLS router logs
docker compose logs -f caddy                         # HTTPS cert & proxy logs
docker compose restart backend                       # Restart backend only
```

### Important File Paths
- **Pi config:** `/etc/a1cam/edge.yaml` (and optional `/etc/a1cam/edge.env`)
- **Pi binary:** `/usr/local/bin/a1cam-edge`
- **Pi systemd unit:** `/etc/systemd/system/a1cam-edge.service`
- **OCI env & stack:** `/opt/a1-mini-ext-camera/deploy/oci/.env` & `docker-compose.yml`

---

*Enjoy watching your Bambu Lab A1 mini prints from anywhere in the world!*
*Back to the [Table of Contents](README.md) · Project [README](../../README.md)*
