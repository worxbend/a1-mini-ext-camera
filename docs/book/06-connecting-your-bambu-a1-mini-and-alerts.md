# Chapter 6: Connecting Your Bambu A1 Mini, Timelapses & Alerts

> *"Watch your nozzle temperature, layer count, and ETA right over live video — and wake up to a finished MP4 timelapse and a Telegram message."*

In this chapter, you will connect your Raspberry Pi Zero 2 W to your **Bambu Lab A1 mini** over your private home Wi-Fi (strictly **read-only**!), turn on automatic **Hybrid Print Timelapses**, and set up **Telegram, Discord, or Webhook alerts**.

---

## Step 6.1 — Find Your A1 Mini's 3 Local Credentials

Walk over to your Bambu Lab A1 mini's touchscreen and jot down three items:

1. **IP Address & LAN Access Code:**
   - Tap **Settings (gear icon) → LAN Only Mode** *(or **Settings → Network**)* on the A1 mini screen.
   - Write down:
     - **IP Address** (e.g., `192.168.1.50`)
     - **Access Code** (8 characters, e.g., `12345678`)
2. **Serial Number:**
   - Tap **Settings → Device** on the A1 mini screen.
   - Write down the **Serial Number** (15 alphanumeric characters, e.g., `0309DA000000001`).

> **💡 TIP (Do This Once in Your Router!):** Log into your home Wi-Fi router and create a **DHCP Reservation** (static LAN IP) for your A1 mini so its IP address never changes after a power outage!

> **🔧 TECHNICAL STUFF (Why You Don't Need Developer Mode):** You do **NOT** need to turn on LAN-Only Developer Mode or break Bambu Handy cloud features! Our `a1cam-edge` agent is strictly **read-only** — it only listens to `device/<serial>/report` on LAN port `8883` and **never** publishes any control command to your printer.

---

## Step 6.2 — (Optional) Pin Your Printer's TLS Fingerprint

The A1 mini encrypts local MQTT over TLS port `8883` using a self-signed certificate. If you want extra zero-trust verification on your LAN, run this one-liner from your Pi Zero 2 W to print its 64-character SHA-256 fingerprint:

```bash
openssl s_client -connect 192.168.1.50:8883 </dev/null 2>/dev/null \
  | openssl x509 -noout -fingerprint -sha256 \
  | cut -d= -f2 | tr -d ':' | tr '[:upper:]' '[:lower:]'
```
*(Skip this if you like — leaving `tls_sha256: ""` still uses TLS 1.2+ encryption on your LAN.)*

---

## Step 6.3 — Enable Bambu Telemetry in `/etc/a1cam/edge.yaml`

SSH into your Pi (`ssh pi@a1cam.local`) and open `/etc/a1cam/edge.yaml`:

```bash
sudo nano /etc/a1cam/edge.yaml
```

Update the `printer:` block at the bottom:

```yaml
printer:
  enabled: true
  host: "192.168.1.50"
  port: 8883
  serial: "0309DA000000001"
  access_code: "12345678"
  # Optional: paste the 64-hex fingerprint from Step 6.2, or leave ""
  tls_sha256: ""
```

Save (`Ctrl+O`, `Enter`, `Ctrl+X`), validate, and restart `a1cam-edge`:

```bash
sudo a1cam-edge -config /etc/a1cam/edge.yaml -check-config
sudo systemctl restart a1cam-edge
sudo journalctl -u a1cam-edge -n 20 --no-pager
```

Look for `"connected to Bambu A1 mini LAN MQTT (read-only)"`!

Now open **`https://cam.yourdomain.com`** — in the bottom-left corner of your video viewport, you'll see the **Bambu A1 mini HUD**:
- Current state (`IDLE`, `PREPARE`, `RUNNING`, `PAUSE`, `FINISH`, `FAILED`)
- Live **Nozzle** & **Bed** temperatures (`actual / target °C`)
- **Layer `X / Y`**, **Progress % bar**, **ETA**, and **Print Job Name**!

---

## Step 6.4 — Configure Automatic Hybrid Print Timelapses

Your camera platform uses a clever **Hybrid Timelapse** design built specifically for the passively cooled Pi Zero 2 W and OCI's Always Free tier:

- **When nobody is watching live:** Every time your A1 mini advances a layer (or every `N` seconds), the Pi snaps one crisp still JPEG (`rpicam-still`) and uploads it to your OCI server's local staging folder — almost **zero Pi heat** and tiny Wi-Fi upload!
- **When you ARE watching live:** The Pi never interrupts your live video — instead, your OCI server silently extracts the timelapse frame straight from MediaMTX using `ffmpeg`!
- **When the print finishes:** Your OCI server stitches all staged JPEGs into a silky H.264 MP4 timelapse + poster thumbnail, uploads just **2 objects** to Oracle Object Storage, deletes all raw JPEGs, and pops the finished timelapse right into your **Media Gallery**!

```mermaid
flowchart TD
    Layer["Bambu A1 mini advances a layer<br/>(or interval timer fires)"] --> Check{"Is someone watching<br/>live video right now?"}
    Check -- "No (Pi CSI is idle)" --> Idle["Pi runs rpicam-still<br/>Uploads 1 JPEG to OCI staging"]
    Check -- "Yes (rpicam-vid holds CSI)" --> Active["OCI extracts 1 frame from<br/>internal MediaMTX RTSP via ffmpeg"]
    Idle --> Stage["Local OCI Staging Folder<br/>(/data/staging/timelapses)"]
    Active --> Stage
    Stage -- "Print finishes!" --> Stitch["OCI ffmpeg stitches MP4 + poster<br/>Deletes raw JPEGs immediately"]
    Stitch --> Upload["Upload ONLY 2 objects to<br/>Oracle Object Storage!"]
```

To tune your timelapse settings:
1. In the WebUI, click **Controls**.
2. Scroll to **Auto Print Timelapse**:
   - Check **Enabled**.
   - **Trigger:**
     - **`Bambu Layer Change`** *(recommended!)* — captures one frame per printed layer for buttery-smooth growing-object timelapses.
     - **`Time Interval`** — captures every `N` seconds (great for long flat prints or non-Bambu cameras).
     - **`Layer + Interval`** — captures on layer changes *and* periodic ticks.
   - **Output FPS:** `24` (smooth cinema speed; raise to `30` for fast prints).
3. Click **Apply Settings**.

> **💡 TIP:** Want a timelapse when the A1 mini isn't printing (or on a second non-printer camera)? You can also start and finish a **Manual Timelapse** right from the **Live Monitor** toolbar!

---

## Step 6.5 — Set Up Alerts (Telegram, Discord, or Webhook)

Never walk in to discover a spaghetti monster or an overheated Pi again!

1. Open the **Alerts** tab in `https://cam.yourdomain.com`.
2. On the right (**Add Alert Channel**), choose your favorite provider:
   - **Telegram Bot:**
     1. Message `@BotFather` in Telegram → send `/newbot` → copy the **Bot Token**.
     2. Send a message to your new bot, then grab your **Chat ID** (e.g., via `@userinfobot`).
     3. Paste **Bot Token** and **Chat ID**, name it (e.g. `My Phone`), and click **Add Channel**.
   - **Discord Webhook:**
     1. In your Discord server → **Channel Settings → Integrations → Webhooks → New Webhook → Copy Webhook URL**.
     2. Paste the URL and click **Add Channel**.
   - **Generic HMAC Webhook:**
     1. Enter any HTTPS endpoint URL + optional **HMAC Secret** (signed in `X-A1Cam-Signature: sha256=...`).
3. Click **Send Test** next to your new channel — your phone should buzz within 1–2 seconds!
4. Customize your **Alert Rules** right below (enable/disable individual rules, tune your Pi overheat threshold °C, cooldown minutes, and OCI storage quota warning %).

---

## ✅ Chapter 6 Checkpoint

Celebrate — you've built the entire platform! Verify:
- [ ] Bambu Lab A1 mini HUD displays live nozzle & bed temperatures in the WebUI.
- [ ] Auto Print Timelapse is enabled in **Controls**.
- [ ] Clicking **Send Test** on your Telegram/Discord/Webhook channel delivers a notification immediately.
- [ ] Running a quick 10-minute test print automatically produces a playable MP4 timelapse in **Media Gallery**!

Now flip to **[Chapter 7: Everyday Use, Backups & Troubleshooting Cheat Sheet](07-everyday-use-backups-and-troubleshooting.md)** to master daily shortcuts, install the WebUI as a phone app, and keep a quick-fix reference handy.
