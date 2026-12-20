# Chapter 4: Deploying the Server Stack & Signing Into the WebUI

> *"Three tiny containers, one `.env` file, one command — and your private cloud studio springs to life with automatic HTTPS."*

In this chapter, you will install Docker on your OCI ARM64 VM, download the `a1-mini-ext-camera` repository, fill out your private `.env` file, launch **Caddy + MediaMTX + `a1cam-backend`**, log into your shiny new WebUI over HTTPS, and generate the secret token your Raspberry Pi will use in Chapter 5.

```mermaid
flowchart LR
    User["Browser / Phone<br/>https://cam.yourdomain.com"] -- ":443 HTTPS" --> Caddy["Caddy Container<br/>Auto Let's Encrypt TLS"]
    Caddy -- "Static files (/)" --> WebUI["SolidJS v2 WebUI"]
    Caddy -- "/api/*, /ws/*, /agent/*" --> Backend["a1cam-backend :8080<br/>Auth · SQLite · Range Proxy"]
    Caddy -- "/whep/*, /hls/*<br/>(Location rewrite)" --> MTX["MediaMTX :8889 / :8888"]
    MTX -- "POST /internal/mediamtx/auth" --> Backend
    Backend <--> OCI[("Oracle Object Storage<br/>Private Bucket")]
```

---

## Step 4.1 — Install Docker & Docker Compose on Your OCI VM

SSH into your Oracle Cloud server (`ssh ubuntu@<YOUR_OCI_PUBLIC_IP>`) and install official Docker Engine + Compose:

```bash
curl -fsSL https://get.docker.com | sudo sh
sudo usermod -aG docker "$USER"
newgrp docker
```

Verify Docker works without `sudo`:
```bash
docker --version
docker compose version
```

---

## Step 4.2 — Download the Project onto Your OCI VM

Clone the public repository into `/opt/a1-mini-ext-camera`:

```bash
sudo mkdir -p /opt/a1-mini-ext-camera
sudo chown "$USER:$USER" /opt/a1-mini-ext-camera
git clone https://github.com/worxbend/a1-mini-ext-camera.git /opt/a1-mini-ext-camera
cd /opt/a1-mini-ext-camera/deploy/oci
```

---

## Step 4.3 — Configure Your Private `.env` File

Copy the starter template:
```bash
cp .env.example .env
chmod 600 .env
```

First, generate a strong random **AES encryption passphrase** for your Pi-to-cloud SRT video stream (SRT requires 10–79 characters; 32 characters is ideal):
```bash
openssl rand -base64 24
```
Copy that random string! Now open `.env` in `nano`:
```bash
nano .env
```

Fill in these key lines (leave everything else at its smart default):

```dotenv
# 1. Your domain pointing to this OCI VM (Caddy fetches Let's Encrypt HTTPS automatically!)
A1CAM_DOMAIN=cam.yourdomain.com

# 2. Your private WebUI owner login (only used on the very first run to create the admin account)
A1CAM_ADMIN_USER=admin
A1CAM_ADMIN_PASSWORD=Pick-A-Long-Strong-Password-Here!

# 3. Paste the random string from `openssl rand -base64 24` above
A1CAM_SRT_PASSPHRASE=paste-your-generated-srt-passphrase-here

# 4. Your Private Oracle Object Storage bucket from Chapter 3 (zero static OCI keys!)
A1CAM_STORAGE_DRIVER=oci
A1CAM_OCI_AUTH_MODE=instance_principal
A1CAM_OCI_NAMESPACE=your-oci-namespace-from-ch3
A1CAM_OCI_BUCKET=a1cam-media
A1CAM_OCI_REGION=eu-frankfurt-1
A1CAM_OCI_KEY_PREFIX=

# 5. Always Free stewardship (18 GB keeps a 2 GB safety margin under OCI's 20 GB limit!)
A1CAM_STORAGE_QUOTA_GB=18
A1CAM_BACKUP_ENABLED=true
A1CAM_BACKUP_KEEP_DAYS=14
```

Save and exit (`Ctrl+O`, `Enter`, `Ctrl+X`).

> **⚠️ WATCH OUT!** Never commit `.env` anywhere! Our `.gitignore` already ignores `deploy/oci/.env`, and `chmod 600 .env` keeps it readable only by your user.

---

## Step 4.4 — Launch the Stack!

Build and start all three containers (`backend`, `mediamtx`, and `caddy`):

```bash
docker compose up -d --build
```

*(The very first build compiles the Go backend and SolidJS v2 WebUI natively on ARM64 — it takes about 60–90 seconds. Subsequent restarts take 2 seconds!)*

Watch the startup logs to confirm everything came up happy:
```bash
docker compose ps
docker compose logs -f --tail=40
```

Look for these healthy signs:
- **`backend`** shows `healthy`, logs `"starting a1cam-backend"` with `"storage_driver": "oci"`, and `"bootstrapped initial admin user"`.
- **`mediamtx`** logs listeners ready on `:8554` (internal RTSP), `:8890` (SRT), `:8889` / `:8189` (WebRTC), and `:8888` (LL-HLS).
- **`caddy`** logs `"certificate obtained successfully"` for `cam.yourdomain.com`!

Press `Ctrl+C` to exit the log viewer (the containers keep running in the background!).

> **💡 TIP:** Want to double-check that your OCI Instance Principal permissions work right away? Once you sign in below, head to **Media Gallery** and click **Backup DB Now** — if a backup uploads without error, your keyless Oracle Object Storage IAM policy is 100% verified!

---

## Step 4.5 — Sign Into the WebUI & Enroll Your Camera

1. Open your browser (phone or laptop) and visit:
   ```text
   https://cam.yourdomain.com
   ```
   You should see a shiny green HTTPS padlock and the dark studio **A1 Mini External Camera** login screen!
2. Sign in with the `A1CAM_ADMIN_USER` and `A1CAM_ADMIN_PASSWORD` you put in `.env`.
3. Click **`+ Camera`** in the top-right bar (or **Enroll First Camera**).
4. Enter:
   - **Camera Name:** `A1 Mini Bed`
   - **Slug:** `a1-mini`
5. Click **Create Camera & Generate Token**.
6. A one-time **`a1cam_...` bearer token** and a ready-to-paste `edge.yaml` snippet appear on screen!
   - **Copy that snippet right now** into a temporary note — for security, the backend only stores a SHA-256 hash of the token and will never show the plain token again! *(Don't worry if you lose it: you can always click **Controls → Rotate Edge Bearer Token** to generate a fresh one.)*

---

## ✅ Chapter 4 Checkpoint

Before jumping back to your Raspberry Pi, verify:
- [ ] `docker compose ps` shows `caddy`, `backend`, and `mediamtx` all running (`backend` is `healthy`).
- [ ] `https://cam.yourdomain.com` loads with a valid HTTPS certificate (no browser warning!).
- [ ] You signed in and created your `A1 Mini Bed` (`a1-mini`) camera.
- [ ] You copied your one-time `a1cam_...` bearer token.

Your public cloud control plane is live! Now let's wake up your Raspberry Pi Zero 2 W and connect it in **[Chapter 5: Installing the Pi Camera Agent (`a1cam-edge`)](05-installing-the-pi-edge-agent.md)**.
