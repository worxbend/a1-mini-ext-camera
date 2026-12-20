# Chapter 2: Flashing Raspberry Pi OS Lite (64-Bit) & Testing the Camera

> *"No monitor, no keyboard, no mouse needed — we're going headless like pros!"*

In this chapter, you will flash **64-bit Raspberry Pi OS Lite** onto your microSD card using the official Raspberry Pi Imager, pre-configure Wi-Fi and SSH so your Pi connects automatically on first boot, log in over SSH, and prove that your M12 CSI camera takes crisp photos before we install any cloud software.

![Raspberry Pi Zero 2 W Port Map for Beginners](images/fig_pizero2w_ports.jpg)
*Figure 2.1 — Know your Pi Zero 2 W ports: MicroSD on the left, 22-pin CSI on the right, and **5V 2.5A power** goes in the right-most **Micro-USB PWR** port!*

```mermaid
flowchart LR
    Flash["1. Flash Pi OS Lite 64-bit<br/>(Raspberry Pi Imager)"] --> Cust["2. Pre-Set 2.4 GHz Wi-Fi<br/>& SSH in Imager"]
    Cust --> Boot["3. Insert MicroSD & Power<br/>(Wait ~2 min first boot)"]
    Boot --> SSH["4. SSH into pi@a1cam.local<br/>(Verify aarch64)"]
    SSH --> Cam["5. Run rpicam-hello<br/>--list-cameras"]
    Cam -- "Sensor listed!" --> Ready["Ready for Chapter 3"]
    Cam -- "No cameras?" --> Overlay["Set dtoverlay=ov5647<br/>or imx219 + check ribbon"]
    Overlay --> Cam
```

---

## Step 2.1 — Install Raspberry Pi Imager

On your laptop or desktop computer (Windows, macOS, or Linux):
1. Download and install the official **Raspberry Pi Imager** from [raspberrypi.com/software](https://www.raspberrypi.com/software/).
2. Insert your microSD card (16 GB – 64 GB) into your computer's card reader.

> **⚠️ WATCH OUT!** Flashing erases **everything** on the selected microSD card. Double-check you picked the SD card and not an external USB drive!

---

## Step 2.2 — Choose the Exact Right OS (64-Bit Lite!)

Open **Raspberry Pi Imager** and select these three options:

1. **Raspberry Pi Device:** `Raspberry Pi Zero 2 W`
2. **Operating System:** Click *Raspberry Pi OS (other)* → **`Raspberry Pi OS Lite (64-bit)`** (Bookworm or newer).
   - **Why 64-bit (`aarch64`)?** Our compiled `a1cam-edge-linux-arm64` binary is 64-bit ARMv8! If you accidentally flash 32-bit OS, the installer will politely refuse to run.
   - **Why Lite (no desktop)?** The Pi Zero 2 W has **512 MB of RAM**. Skipping the graphical desktop leaves almost all of that RAM free for smooth hardware H.264 video capture!
3. **Storage:** Select your microSD card.

---

## Step 2.3 — Pre-Configure Wi-Fi & SSH ("Edit Settings")

Click **Next** → when Imager asks *"Would you like to apply OS customisation settings?"*, click **EDIT SETTINGS** (this saves you from ever needing a Mini-HDMI cable!):

### General Tab
- **Set hostname:** `a1cam` *(so you can connect to `a1cam.local`!)*
- **Set username and password:** e.g., username `pi` and a strong password you'll remember.
- **Configure wireless LAN:**
  - **SSID:** Your **2.4 GHz** home Wi-Fi network name (exact spelling & capitalization!).
  - **Password:** Your Wi-Fi password.
  - **Wireless LAN country:** Your 2-letter country code (e.g., `US`, `DE`, `UA`, `GB` — required or Linux keeps the Wi-Fi radio turned off!).
- **Set locale settings:** Choose your timezone.

> **⚠️ WATCH OUT (The #1 Pi Zero 2 W Wi-Fi Gotcha!):** The Raspberry Pi Zero 2 W **ONLY has a 2.4 GHz Wi-Fi radio** — it literally cannot see 5 GHz-only networks! Make sure you enter your 2.4 GHz (or combined 2.4/5 GHz) SSID.

### Services Tab
- Check **Enable SSH**.
- Choose either **Use password authentication** (easiest) or **Allow public-key authentication only** (paste your `~/.ssh/id_ed25519.pub` — recommended if you already use SSH keys!).

Click **Save** → **Yes** to apply settings → **Yes** to flash! Grab a coffee while it writes and verifies (~2–4 minutes).

---

## Step 2.4 — First Boot & Logging In Over SSH

1. Safely eject the microSD card from your computer.
2. Slide it into your Pi Zero 2 W through the thumb-scoop on `case_rear` (contacts facing the Pi PCB).
3. Plug your **5V 2.5A** Micro-USB power adapter into the wall!
4. **Be patient on first boot!** The green LED on the Pi will blink irregularly for **90–120 seconds** while it expands the filesystem, generates SSH keys, and joins Wi-Fi (it even reboots itself once automatically).
5. Open a terminal on your computer (Terminal on macOS/Linux, PowerShell on Windows) and connect:

```bash
ssh pi@a1cam.local
```

Type `yes` to accept the host fingerprint, enter your password (if not using SSH keys), and — *ta-da!* — you should see `pi@a1cam:~ $`.

> **💡 TIP:** If `a1cam.local` doesn't resolve on your network, check your Wi-Fi router's "Connected Devices" page for a device named `a1cam` and connect by its IP instead (e.g., `ssh pi@192.168.1.42`). While you're in your router settings, give the Pi a **DHCP reservation** so its IP never changes!

---

## Step 2.5 — Verify 64-Bit Architecture & Update the OS

Run these quick checks on the Pi:

```bash
uname -m
```
It **must** print:
```text
aarch64
```
*(If it prints `armv7l`, you accidentally flashed 32-bit OS — go back to Step 2.2 and pick **64-bit**!)*

Now install the latest security updates:
```bash
sudo apt update && sudo apt full-upgrade -y
```
*(This takes 3–5 minutes on a Pi Zero 2 W; reboot with `sudo reboot` if the kernel updated.)*

---

## Step 2.6 — Test Your M12 CSI Camera *Right Now*

Before we touch the cloud, let's prove your ribbon cable and M12 sensor work cleanly!

```bash
rpicam-hello --list-cameras
```

**Happy output** looks something like this (your sensor model may be `ov5647`, `imx219`, `imx477`, etc.):
```text
Available cameras
-----------------
0 : ov5647 [2592x1944 10-bit GBRG] (/base/soc/i2c0mux/i2c@1/ov5647@36)
    Modes: 'SGBRG10_CSI2P' : 640x480 [58.92 fps] ...
```

Now grab a quick test photo and check your Pi's idle temperature:
```bash
rpicam-still --nopreview -t 1000 -o ~/test.jpg
ls -lh ~/test.jpg
vcgencmd measure_temp
vcgencmd get_throttled
```
- `~/test.jpg` should be ~200 KB – 2 MB.
- `vcgencmd measure_temp` should read roughly `38–50°C` at idle.
- `vcgencmd get_throttled` should print `throttled=0x0` (meaning your 5V power supply is rock-solid!).

### ⚠️ What If `rpicam-hello --list-cameras` Says *"No cameras available"*?

Don't panic! There are only two usual culprits:

1. **Third-party M12 sensor isn't auto-detected** (super common on generic OV5647 / IMX219 M12 boards!):
   Open `/boot/firmware/config.txt`:
   ```bash
   sudo nano /boot/firmware/config.txt
   ```
   Find `camera_auto_detect=1`, change it to `0`, and add the overlay for your M12 camera sensor right underneath:
   ```ini
   camera_auto_detect=0
   dtoverlay=ov5647
   ```
   *(If your M12 module is a v2 8MP sensor, use `dtoverlay=imx219` instead!)*
   Save (`Ctrl+O`, `Enter`, `Ctrl+X`), run `sudo reboot`, and re-test `rpicam-hello --list-cameras`.

2. **Ribbon cable upside-down or slightly crooked:**
   Unplug power, pop the 4 M2.5 screws, and re-seat both ends of the FFC ribbon using Step 1.6 (silver contacts facing the green PCB on BOTH ends!).

Clean up your test file when done:
```bash
rm -f ~/test.jpg
```

---

## Step 2.7 — Protect Your MicroSD Card (2-Minute Longevity Upgrade)

> **🔧 TECHNICAL STUFF:** MicroSD cards wear out if Linux writes gigabytes of text logs over months. Our `a1cam-edge` agent never writes video to the SD card, and capping `systemd-journald` keeps logs tiny and safe!

Run this quick command to cap system logs in RAM (`32 MB` max):
```bash
sudo mkdir -p /etc/systemd/journald.conf.d
sudo tee /etc/systemd/journald.conf.d/a1cam-sd-save.conf >/dev/null <<'EOF'
[Journal]
Storage=volatile
RuntimeMaxUse=32M
EOF
sudo systemctl restart systemd-journald
```

---

## ✅ Chapter 2 Checkpoint

Before heading to Oracle Cloud, verify:
- [ ] You can SSH into `pi@a1cam.local`.
- [ ] `uname -m` prints `aarch64`.
- [ ] `rpicam-hello --list-cameras` lists your M12 CSI camera.
- [ ] `vcgencmd get_throttled` returns `throttled=0x0`.

Your Pi Zero 2 W hardware & OS are 100% ready! Leave it powered on (or unplug it until Chapter 5) and jump into **[Chapter 3: Setting Up Your Free Oracle Cloud Server](03-setting-up-oracle-cloud-server.md)**.
