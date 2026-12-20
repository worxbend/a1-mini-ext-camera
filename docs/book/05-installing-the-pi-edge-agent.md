# Chapter 5: Installing the Camera Software (`a1cam-edge`) on Your Pi Zero 2 W

> *"This is the magic chapter — in ten minutes, live video from your 3D printer will pop up on your phone!"*

In this chapter, you will copy our lightweight static `arm64` edge daemon (`a1cam-edge`) onto your Raspberry Pi Zero 2 W, run the idempotent installer, paste your secret camera token from Chapter 4, start the systemd service, and twist the M12 lens until your Bambu Lab A1 mini nozzle is razor-sharp!

---

## Step 5.1 — Get the `a1cam-edge` Binary & Installer onto Your Pi

Pick whichever path is easiest for you:

### Path A — Build on Your Computer & Copy Over SSH (Fastest from Source)
On your laptop/desktop (inside your local clone of `a1-mini-ext-camera`):
```bash
# Cross-compile the static 64-bit ARM binary (takes ~5 seconds!)
just build-arm64

# Copy the binary and Pi installer files to your Pi Zero 2 W
ssh pi@a1cam.local "mkdir -p ~/a1cam-install"
scp dist/a1cam-edge-linux-arm64 \
    deploy/pi/install.sh \
    deploy/pi/a1cam-edge.service \
    deploy/pi/edge.yaml.example \
    pi@a1cam.local:~/a1cam-install/
```

### Path B — Download a Tagged GitHub Release Directly on the Pi
SSH into your Pi (`ssh pi@a1cam.local`) and download the release files (`a1cam-edge-linux-arm64`, `SHA256SUMS.txt`, and `deploy/pi/*`):
```bash
mkdir -p ~/a1cam-install && cd ~/a1cam-install
# Download the latest release assets (replace vX.Y.Z with the release tag)
curl -fLO "https://github.com/worxbend/a1-mini-ext-camera/releases/download/vX.Y.Z/a1cam-edge-linux-arm64"
curl -fLO "https://github.com/worxbend/a1-mini-ext-camera/releases/download/vX.Y.Z/SHA256SUMS.txt"
curl -fLO "https://raw.githubusercontent.com/worxbend/a1-mini-ext-camera/main/deploy/pi/install.sh"
curl -fLO "https://raw.githubusercontent.com/worxbend/a1-mini-ext-camera/main/deploy/pi/a1cam-edge.service"
curl -fLO "https://raw.githubusercontent.com/worxbend/a1-mini-ext-camera/main/deploy/pi/edge.yaml.example"
chmod +x install.sh
```

> **💡 TIP:** If `SHA256SUMS.txt` sits right next to `a1cam-edge-linux-arm64`, `install.sh` automatically verifies the SHA-256 cryptographic checksum before installing!

---

## Step 5.2 — Run the One-Command Pi Installer

SSH into your Pi Zero 2 W (`ssh pi@a1cam.local`) and run:

```bash
cd ~/a1cam-install
chmod +x install.sh
sudo ./install.sh ./a1cam-edge-linux-arm64
```

What does `install.sh` do behind the scenes?
1. Confirms your Pi is running 64-bit `aarch64`.
2. Installs `ffmpeg`, `ca-certificates`, and `rpicam-apps-lite` (the super-lightweight CSI camera tools with zero desktop bloat).
3. Creates a dedicated unprivileged `a1cam` system user in the `video` and `render` groups.
4. Copies `/usr/local/bin/a1cam-edge` atomically and installs the hardened `systemd` unit (`/etc/systemd/system/a1cam-edge.service`).
5. Creates a starter configuration file at **`/etc/a1cam/edge.yaml`** (`chmod 640`, owned by `root:a1cam`) and pauses cleanly so you can paste your token!

---

## Step 5.3 — Configure `/etc/a1cam/edge.yaml`

Open the configuration file with `nano`:
```bash
sudo nano /etc/a1cam/edge.yaml
```

Update the `backend:` section with your domain and the one-time `a1cam_...` token you copied in Chapter 4:

```yaml
backend:
  url: https://cam.yourdomain.com
  token: "a1cam_PASTE_YOUR_ONE_TIME_TOKEN_HERE"

camera:
  # Default 1080p15 looks crisp and stays cool in the passively cooled enclosure.
  # You can switch between 1080p15, 720p24, and 480p15 live from the WebUI anytime!
  default_preset: 1080p15
  controls:
    rotation_deg: 0     # Change to 180 if your camera is upside-down!
    hflip: false
    vflip: false
    ev: 0.0
    awb: auto
  rpicam_vid_bin: rpicam-vid
  rpicam_still_bin: rpicam-still
  ffmpeg_bin: ffmpeg

thermal:
  # Passive-cooling guardrails for the A1Mini-PiZero-Cam case
  warn_temp_c: 72.0
  step_down_temp_c: 82.0

telemetry:
  interval_sec: 5

# We'll enable Bambu Lab A1 mini telemetry in Chapter 6!
printer:
  enabled: false
```

Save and exit (`Ctrl+O`, `Enter`, `Ctrl+X`).

> **🔧 TECHNICAL STUFF (Optional Secret Split):** Prefer keeping secrets out of YAML files? You can leave `token` blank in `/etc/a1cam/edge.yaml` and put `A1CAM_EDGE_TOKEN=a1cam_...` inside `/etc/a1cam/edge.env` (`chmod 640`, `chown root:a1cam`). Our `systemd` unit loads `/etc/a1cam/edge.env` automatically!

---

## Step 5.4 — Run the Built-In Self-Test (`-check-config`)

Before starting the service, let `a1cam-edge` verify your config syntax **and** probe every required Pi camera binary:

```bash
sudo a1cam-edge -config /etc/a1cam/edge.yaml -check-config
```

You should see a friendly green checklist like:
```text
config ok (/etc/a1cam/edge.yaml)
edge dependencies:
  [ok]      rpicam-vid     (required) -> /usr/bin/rpicam-vid
  [ok]      rpicam-still   (required) -> /usr/bin/rpicam-still
  [ok]      ffmpeg         (required) -> /usr/bin/ffmpeg
  [ok]      vcgencmd       (optional) -> /usr/bin/vcgencmd
  [ok]      iwgetid        (optional) -> /usr/sbin/iwgetid
  [ok]      thermal_zone0  (optional) -> /sys/class/thermal/thermal_zone0/temp
```

*(If `iwgetid` shows `[missing]`, that's totally optional — install `sudo apt install -y wireless-tools` if you want your Wi-Fi network name displayed alongside RSSI in the HUD.)*

---

## Step 5.5 — Start `a1cam-edge` & Watch Your First Live Stream!

Enable the service so it starts automatically every time the Pi boots, and start it now:

```bash
sudo systemctl enable --now a1cam-edge
sudo systemctl status --no-pager a1cam-edge
```

Watch the live log for a few seconds (`Ctrl+C` to exit):
```bash
sudo journalctl -u a1cam-edge -f
```
You should see `"connected to OCI backend WSS"`!

Now grab your phone or laptop and open **`https://cam.yourdomain.com`**:
1. Your **`A1 Mini Bed`** camera dot turns **bright green (Online)**!
2. Because it's in **On-Demand** mode, the backend automatically sends `start_stream` to your Pi.
3. Within **~2–3 seconds**, live **WebRTC** video from your A1 mini appears right in the browser, with the translucent **Pi Zero 2 W Telemetry HUD** in the top-left showing CPU temperature (`°C`), Wi-Fi signal (`dBm`), bitrate/FPS, RAM, and uptime!

```mermaid
sequenceDiagram
    participant Phone as Your Browser / Phone
    participant OCI as OCI Backend
    participant Pi as Pi Zero 2 W (a1cam-edge)
    participant MTX as MediaMTX

    Phone->>OCI: Open WebUI (POST /watch)
    OCI->>Pi: WSS: start_stream (short-lived SRT token)
    Pi->>MTX: Push encrypted SRT H.264 (:8890/udp)
    MTX->>OCI: Verify token (/internal/mediamtx/auth)
    OCI-->>Phone: Playback token + WHEP/HLS URLs
    MTX-->>Phone: Live sub-second WebRTC video (:8189)
    Note over Phone,Pi: Close browser tab -> 60s grace timer expires
    OCI->>Pi: WSS: stop_stream (Pi returns to cool idle!)
```

---

## Step 5.6 — Dial In Razor-Sharp Focus & Orientation

M12 lenses are manually focused — and now that you have sub-second live video right on your phone, focusing takes 30 seconds!

1. Put a small test object (or your favorite Benchy) right in the center of the A1 mini build plate.
2. Hold your phone right beside the printer showing the live `https://cam.yourdomain.com` feed.
3. Slowly twist the knurled M12 lens barrel clockwise/counter-clockwise until the nozzle tip and build plate texture snap into tack-sharp focus!
4. If the image looks upside-down, click **Controls** in the WebUI → set **Rotation** to **`180° (ISP upside-down)`** → click **Apply Settings**.
   - *(Remember: `0°` and `180°` run zero-cost inside the Pi's hardware ISP; `90°` and `270°` rotate cleanly in the browser and MP4 metadata with zero Pi CPU overhead!)*
5. Click **Snapshot** in the toolbar — a JPEG downloads immediately AND shows up in the **Media Gallery** tab (stored safely in your private Oracle Object Storage bucket!).

---

## ✅ Chapter 5 Checkpoint

Before adding your Bambu printer telemetry, verify:
- [ ] `sudo systemctl status a1cam-edge` shows `active (running)`.
- [ ] Live WebRTC video streams smoothly in `https://cam.yourdomain.com` (and shows `webrtc` badge, not stuck on `connecting`).
- [ ] Pi Telemetry HUD displays CPU temp and Wi-Fi RSSI.
- [ ] Clicking **Snapshot** saves a crisp image to **Media Gallery** (confirming Oracle Object Storage works end-to-end!).
- [ ] Closing the browser tab stops `rpicam-vid` on the Pi after ~60 seconds (you can verify with `pgrep rpicam-vid` returning empty!).

You officially have a working cloud-connected Raspberry Pi studio camera! Now let's unlock the magic 3D-printer features in **[Chapter 6: Connecting Your Bambu A1 Mini, Timelapses & Alerts](06-connecting-your-bambu-a1-mini-and-alerts.md)**.
