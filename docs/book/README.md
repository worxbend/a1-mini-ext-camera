# Building Your Bambu Lab A1 Mini Pi Zero 2 W Camera

### *The Complete, No-Panic, Step-by-Step Book — From Bare 3D-Printed Plastic to Live Cloud Video & Automatic Print Timelapses*

![A1 Mini Pi Zero 2 W Cloud Camera System Flow](images/fig_book_cover_flow.jpg)

Welcome! If you have ever stared at a tiny Raspberry Pi Zero 2 W, a delicate camera ribbon cable, and an Oracle Cloud dashboard and thought *"Where on earth do I even start?"* — **this book was written for you.**

You do **not** need to be a Linux sysadmin, a networking wizard, or a cloud architect to build this project. Every single chapter walks you through one concrete milestone at a time, explains *why* each step matters in plain English, warns you right before the classic beginner traps, and gives you a clear **Checkpoint** so you know everything works before moving on.

---

## What You Are Going to Build

By the end of Chapter 6, you will have a tiny, silently cooled studio camera clipped right onto your **Bambu Lab A1 mini's** X-axis arm that:

- Streams crisp, sub-second live H.264 video from your printer to your phone or laptop **anywhere in the world** — without opening a single scary port on your home router.
- Sleeps peacefully when nobody is watching (**On-Demand mode**) so your passively cooled Pi stays cool and your home upload bandwidth stays free — then wakes up automatically in ~2–3 seconds the moment you open your browser.
- Displays a live **Bambu Lab A1 mini HUD** right on top of the video (nozzle & bed temperatures, current layer, progress bar, ETA, filename) using strictly **read-only** local LAN telemetry.
- Automatically captures **print timelapses** and saves snapshots and video clips into a private **Oracle Cloud Object Storage** bucket on Oracle's **Always Free** tier (zero monthly cloud bill!).
- Sends you **Telegram, Discord, or Webhook alerts** when your print finishes, fails, or if the Pi gets too warm.

```mermaid
flowchart LR
    subgraph Home["Home Wi-Fi (Zero Inbound Ports!)"]
        A1["Bambu Lab A1 mini<br/>Read-Only LAN MQTT :8883"]
        Pi["Pi Zero 2 W + M12 Cam<br/>a1cam-edge (On-Demand)"]
        A1 -- "Temps & Layers" --> Pi
    end

    subgraph OCI["Free Oracle Cloud ARM64 VM"]
        Caddy["Caddy :443<br/>Auto-HTTPS + WebUI"]
        MTX["MediaMTX<br/>SRT / WebRTC / LL-HLS"]
        API["a1cam-backend<br/>Auth · SQLite · Timelapses"]
        Bucket[("Oracle Object Storage<br/>Private 20 GB Free Bucket")]
        Caddy --> API
        Caddy --> MTX
        API <--> Bucket
    end

    Phone["Phone / Laptop Browser<br/>Live Video + HUD + Alerts"]

    Pi <-- "Outbound WSS :443" --> Caddy
    Pi -- "Encrypted SRT :8890/udp" --> MTX
    Caddy <-- "HTTPS + WebRTC" --> Phone
    MTX -- "Live Video :8189" --> Phone
```

| Finished Camera Mounted on Your Bambu Lab A1 Mini |
|---|
| ![Finished Camera on A1 mini Hex-Arm](images/01_hero_on_existing_arm.png) |

---

## How to Read This Book (The Icons)

Just like classic *Raspberry Pi* and *For Dummies* guides, keep an eye out for these four callout boxes:

> **💡 TIP:** A shortcut, time-saver, or pro trick that makes life easier.

> **⚠️ WATCH OUT!** A classic beginner trap (like inserting a Pi camera ribbon upside-down or forgetting Ubuntu's sneaky firewall on Oracle Cloud). Read these carefully!

> **🔧 TECHNICAL STUFF:** Optional "under the hood" explanations for the curious. You can safely skip these boxes and still succeed 100%.

> **✅ CHECKPOINT:** A quick test at the end of a section proving everything so far is working before you advance.

---

## Table of Contents

| Chapter | Title | What You'll Accomplish | Est. Time |
|---|---|---|---|
| **Preface** | **Parts, Tools & Shopping List** *(below)* | Gather hardware, screws, filament, and accounts | 10 min |
| **Chapter 1** | [**3D Printing & Assembling the Camera**](01-printing-and-assembling-the-camera.md) | Print the support-free case, install the M12 cam + Pi Zero 2 W, mount on A1 mini | 45 min (+ print) |
| **Chapter 2** | [**Flashing Raspberry Pi OS Lite (64-Bit)**](02-flashing-raspberry-pi-os.md) | Flash microSD, connect to 2.4 GHz Wi-Fi, SSH in, test the CSI camera | 25 min |
| **Chapter 3** | [**Setting Up Your Free Oracle Cloud Server**](03-setting-up-oracle-cloud-server.md) | Launch ARM64 VM, point DNS, create private Object Storage bucket & firewall rules | 30 min |
| **Chapter 4** | [**Deploying the Server & Opening the WebUI**](04-deploying-the-backend-and-webui.md) | Start Caddy + MediaMTX + Go backend, get auto-HTTPS, enroll your camera | 15 min |
| **Chapter 5** | [**Installing the Pi Camera Agent (`a1cam-edge`)**](05-installing-the-pi-edge-agent.md) | Install the daemon, validate config, focus the M12 lens, watch live WebRTC video! | 20 min |
| **Chapter 6** | [**Connecting Your Bambu A1 Mini, Timelapses & Alerts**](06-connecting-your-bambu-a1-mini-and-alerts.md) | Live print HUD, automatic layer timelapses, Telegram/Discord/Webhook alerts | 15 min |
| **Chapter 7** | [**Everyday Use, Backups & Troubleshooting Cheat Sheet**](07-everyday-use-backups-and-troubleshooting.md) | Shortcuts, phone PWA, updates, SQLite backups, and fixing every common hiccup | Reference |

---

## Before You Begin: Complete Shopping List & Tools

Gather everything on your desk before you crack open Chapter 1 so you never have to stop halfway through waiting on a tiny screw.

### 1. Electronics
| Qty | Item | Notes |
|---|---|---|
| 1 | **Raspberry Pi Zero 2 W** | With or without pre-soldered 40-pin GPIO header (the enclosure has full headroom for soldered headers!). *Note: Must be **Zero 2 W** (64-bit), not the older single-core Zero W v1.* |
| 1 | **M12 Raspberry Pi CSI Camera Module** | `21.0 × 13.3 mm` M2 hole pattern, Ø14.5 mm M12 lens barrel (commonly OV5647 or IMX219 sensor). |
| 1 | **Pi Zero CSI Camera Ribbon Cable (FFC)** | 22-pin (0.5 mm pitch) on the Pi Zero end → 15-pin (1.0 mm pitch) on the camera PCB end, ~50–100 mm length. |
| 1 | **MicroSD Card (16 GB – 64 GB)** | Class 10 / A1 or A2 (SanDisk Extreme or Samsung PRO Endurance recommended). |
| 1 | **5V 2.5A Micro-USB Power Supply + Long Cable** | Use a proper wall adapter — **do not** power the Pi from a weak PC USB port or you'll see `UNDERVOLT` warnings! |

### 2. Fasteners & 3D Printing Supplies
| Qty | Item | Purpose |
|---|---|---|
| 4 | **M2 × 5 mm** (or M2 × 6 mm) screws | Mount the M12 camera PCB to `case_front` standoffs |
| 4 | **M2.5 × 20 mm** Socket Head Cap Screws (SHCS) | Clamp `case_rear` + Pi Zero 2 W + `case_front` together cleanly |
| 2 | **M3 × 8 mm** SHCS + **2 × M3 hex nuts** | Lock the chosen Ø10 mm ball adapter into `case_rear` |
| ~26 g | **PETG** *(recommended)* or **Matte PLA / PLA+** | PETG handles warm air near the A1 mini heated bed best |
| 1 | **Existing i-BoxIt A1 mini Hex-Hole Arm** | The popular Ø10 mm 4-prong ball-socket X-axis camera arm already on your A1 mini |

### 3. Basic Tools
- Small **hex keys (Allen wrenches)**: `1.5 mm` (M2), `2.0 mm` (M2.5), and `2.5 mm` (M3) — or matching screwdriver bits.
- A computer with a **microSD card reader** (for flashing Raspberry Pi OS in Chapter 2).
- Optional: tweezers (handy for dropping the two M3 hex nuts into their pockets).

### 4. Cloud & Accounts (All Free / Low-Cost)
- An **Oracle Cloud Infrastructure (OCI)** account (Always Free tier gives you an Ampere A1 ARM64 VM + 20 GB Object Storage for $0/month).
- A **domain name** you control (e.g., `cam.yourdomain.com`) so Caddy can issue a free Let's Encrypt HTTPS padlock automatically.
- Your **Bambu Lab A1 mini** connected to the same home Wi-Fi network as your Pi Zero 2 W.

Ready to turn raw plastic and a $15 computer into a cloud-connected studio camera? **Flip to [Chapter 1: 3D Printing & Assembling the Camera](01-printing-and-assembling-the-camera.md)!**
