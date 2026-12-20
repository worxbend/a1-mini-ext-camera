# Chapter 3: Setting Up Your Free Oracle Cloud (OCI) Server

> *"Cloud consoles look scary because they have 500 buttons — the secret is you only need 4 of them."*

In this chapter, you will create your free **Oracle Cloud ARM64 server**, point your domain name at it, create a **Private Object Storage bucket** for your snapshots, clips, and timelapses, give your server keyless permission to use that bucket, and open the 4 required firewall doors.

---

## Why Oracle Cloud Always Free?

Oracle Cloud's **Always Free** tier gives you generous resources at **$0/month**:
- **Compute:** Up to **4 ARM64 Ampere A1 OCPUs and 24 GB RAM** total (even **1 OCPU + 6 GB RAM** runs our entire camera server at ~2% CPU!).
- **Object Storage:** **20 GB** combined storage + **50,000 API requests/month** + **10 TB/month** outbound data transfer.
- Our backend is engineered specifically for these limits: it keeps a **18 GB** safety ceiling (2 GB buffer below 20 GB), stages raw timelapse frames locally so a 200-layer print only uses **2 Object Storage uploads**, and serves videos directly through your server without creating PAR spam.

---

## Step 3.1 — Launch Your ARM64 Virtual Machine

1. Sign into the **Oracle Cloud Console** (`cloud.oracle.com`).
2. Open the top-left menu (☰) → **Compute → Instances** → click **Create instance**.
3. Configure these settings:
   - **Name:** `a1cam-server`
   - **Image:** Click *Change image* → choose **Canonical Ubuntu 24.04** (or 22.04).
   - **Shape:** Click *Change shape* → **Ampere** → **`VM.Standard.A1.Flex`** (Always Free eligible). Pick **2 OCPUs / 12 GB RAM** (or 1 OCPU / 6 GB RAM — plenty!).
   - **Networking:** Use your default VCN & public subnet, and ensure **Assign a public IPv4 address** is checked.
   - **SSH Keys:** Upload your public SSH key (`~/.ssh/id_ed25519.pub` or `id_rsa.pub`), OR click *Generate a key pair for me* and **download the private key right now** (you won't be able to download it later!).
   - **Boot Volume:** Default (~47–50 GB) is plenty since all durable media goes into Oracle Object Storage.
4. Click **Create**. Wait ~60 seconds until the status icon turns green (**Running**).
5. Copy down two values from the Instance Details page (keep them in a scratch note — **never** commit them to Git!):
   - **Public IPv4 address** (e.g., `203.0.113.42`)
   - **OCID** (click *Copy* next to OCID — starts with `ocid1.instance.oc1...`)

> **💡 TIP (Prevent "Out of Host Capacity" on Free Tier):** If OCI says an Availability Domain is out of A1 capacity, try selecting a different Availability Domain (AD-1 / AD-2 / AD-3) or smaller shape (1 OCPU / 6 GB RAM).

Test SSH into your new cloud server from your computer:
```bash
ssh ubuntu@<YOUR_OCI_PUBLIC_IP>
```
If you see `ubuntu@a1cam-server:~$`, you're in!

---

## Step 3.2 — Point Your Domain Name (DNS `A` Record)

Caddy needs a real domain name to fetch your free Let's Encrypt HTTPS certificate automatically.

1. Log into your domain registrar or DNS provider (Cloudflare, Namecheap, Route 53, Porkbun, etc.).
2. Create an **`A` record**:
   - **Host / Name:** `cam` *(for `cam.yourdomain.com`)*
   - **Type:** `A`
   - **Value / Target:** `<YOUR_OCI_PUBLIC_IP>`
   - **TTL:** Auto or `300`
   - *(If using Cloudflare, turn the orange proxy cloud **OFF / DNS-only (gray cloud)**! Cloudflare's orange proxy blocks raw WebRTC/SRT UDP traffic on ports 8189 and 8890.)*

Verify DNS from your computer:
```bash
ping -c 1 cam.yourdomain.com
```
It should show your OCI public IP! (DNS usually updates in 1–5 minutes.)

---

## Step 3.3 — Create Your Private Oracle Object Storage Bucket

This bucket is where every snapshot, H.264 clip, print timelapse, and daily SQLite backup will live safely off the VM's boot disk.

1. In OCI Console: ☰ → **Storage → Buckets** → select your compartment → click **Create Bucket**.
2. Fill in:
   - **Bucket Name:** `a1cam-media`
   - **Default Storage Tier:** `Standard`
   - **Visibility:** **Private** *(never make it public — your Go backend authenticates every request!)*
   - Leave Object Versioning **unchecked** (so deleted/pruned files immediately free space under the 20 GB Always Free cap).
3. Click **Create**, then click into your new `a1cam-media` bucket and write down these **3 exact values**:
   - **Namespace** (shown under *Bucket Information*, looks like `ax9k2m1p8z0q`)
   - **Bucket Name:** `a1cam-media`
   - **Region Identifier** (look at the top-right region dropdown or console URL, e.g., `eu-frankfurt-1`, `us-ashburn-1`, `uk-london-1`)

---

## Step 3.4 — Give Your VM Keyless Permission (Instance Principals)

> **🔧 TECHNICAL STUFF (Why Keyless Instance Principals Are Awesome):** Normally, apps need static cloud API keys saved in a file — if someone leaks that file, they own your bucket. With **OCI Instance Principals**, Oracle verifies *your VM's hardware identity itself* (like a hotel keycard tied to your room) so there are **zero static OCI keys on disk**!

```mermaid
flowchart LR
    VM["OCI ARM64 VM<br/>(Instance OCID)"] -- "1. Matches rule" --> DG["Dynamic Group<br/>a1cam-oci-vm"]
    DG -- "2. Granted by" --> Pol["IAM Policy<br/>a1cam-media-policy"]
    Pol -- "3. Scoped ONLY to" --> Bucket[("Private Bucket<br/>a1cam-media")]
```

You only do this **once**:

1. In OCI Console: ☰ → **Identity & Security → Domains → Default domain → Dynamic groups** *(or **Identity & Security → Dynamic Groups** in older tenancies)*.
2. Click **Create dynamic group**:
   - **Name:** `a1cam-oci-vm`
   - **Description:** `OCI ARM64 VM running a1-mini-ext-camera`
   - **Rule 1:** Paste your exact Instance OCID from Step 3.1:
     ```text
     instance.id = 'ocid1.instance.oc1.<region>.<paste-your-exact-ocid-here>'
     ```
   - Click **Create**.
3. Now grant that Dynamic Group access to **only** your `a1cam-media` bucket:
   - Go to ☰ → **Identity & Security → Policies** → select the compartment holding your bucket → click **Create Policy**.
   - **Name:** `a1cam-media-policy`
   - **Description:** `Allow a1cam VM to manage objects in a1cam-media bucket`
   - Toggle **Show manual editor** and paste these two lines (replace `<your-compartment>` with your actual compartment name, e.g. `root` or `homelab`; if using an Identity Domain other than default, prefix `Default/` if OCI prompts you):
     ```text
     Allow dynamic-group a1cam-oci-vm to manage objects in compartment <your-compartment> where target.bucket.name='a1cam-media'
     Allow dynamic-group a1cam-oci-vm to read buckets in compartment <your-compartment> where target.bucket.name='a1cam-media'
     ```
   - Click **Create**.

---

## Step 3.5 — Open the 4 Firewall Doors (TWO Places!)

> **⚠️ WATCH OUT (The #1 Oracle Cloud Beginner Trap!):** Oracle Cloud has **TWO** firewalls in front of Ubuntu VMs:
> 1. The **Cloud Network Firewall** (OCI VCN Security List)
> 2. Ubuntu's **OS Firewall** (`iptables` — Oracle's Ubuntu images ship a hidden `REJECT` rule that silently drops ports even after you open them in the OCI Console!)
>
> You **MUST** open the ports in **BOTH** places below.

![Oracle Cloud Two Firewall Doors Diagram](images/fig_oci_two_firewalls.jpg)
*Figure 3.1 — Every packet must clear BOTH Door 1 (OCI VCN Security List) and Door 2 (Ubuntu host `iptables`) before reaching Docker.*

Here are the **only** ports we expose publicly:

| Port | Protocol | What Flows Through It |
|---|---|---|
| **`80`** | TCP | Free Let's Encrypt HTTPS certificate verification & redirect to 443 |
| **`443`** | TCP + UDP | Secure WebUI, API, live telemetry WebSocket, Pi control link, LL-HLS |
| **`8189`** | UDP + TCP | Sub-second WebRTC live video to your browser (UDP + TCP fallback) |
| **`8890`** | UDP | AES-encrypted SRT live video pushed from your Pi Zero 2 W |

### Door 1: OCI VCN Security List (in Oracle Cloud Console)
1. Open your `a1cam-server` instance page → click its **Subnet** link → click the **Default Security List** → click **Add Ingress Rules**.
2. Add ingress rules with Source CIDR **`0.0.0.0/0`** for:
   - TCP Destination Port **`80`**
   - TCP Destination Port **`443`**
   - UDP Destination Port **`443`**
   - UDP Destination Port **`8189`**
   - TCP Destination Port **`8189`**
   - UDP Destination Port **`8890`**

### Door 2: Ubuntu Host `iptables` (via SSH on your OCI VM)
Run these exact commands over SSH on `ubuntu@a1cam-server`:

```bash
sudo iptables -I INPUT 6 -m state --state NEW -p tcp --dport 80 -j ACCEPT
sudo iptables -I INPUT 6 -m state --state NEW -p tcp --dport 443 -j ACCEPT
sudo iptables -I INPUT 6 -m state --state NEW -p udp --dport 443 -j ACCEPT
sudo iptables -I INPUT 6 -m state --state NEW -p udp --dport 8189 -j ACCEPT
sudo iptables -I INPUT 6 -m state --state NEW -p tcp --dport 8189 -j ACCEPT
sudo iptables -I INPUT 6 -m state --state NEW -p udp --dport 8890 -j ACCEPT
sudo netfilter-persistent save
```

*(Running Oracle Linux instead of Ubuntu? Use `sudo firewall-cmd --permanent --add-port=80/tcp --add-port=443/tcp --add-port=443/udp --add-port=8189/udp --add-port=8189/tcp --add-port=8890/udp && sudo firewall-cmd --reload` instead.)*

---

## ✅ Chapter 3 Checkpoint

Before deploying the software, double-check you have:
- [ ] SSH access to your ARM64 OCI VM (`uname -m` prints `aarch64`).
- [ ] `cam.yourdomain.com` resolves to your OCI public IP (and Cloudflare proxy is OFF if using Cloudflare).
- [ ] Private bucket `a1cam-media` created, with Namespace, Bucket Name, and Region written down.
- [ ] Dynamic Group `a1cam-oci-vm` + IAM Policy `a1cam-media-policy` created.
- [ ] Ports `80/tcp`, `443/tcp+udp`, `8189/udp+tcp`, and `8890/udp` opened in **BOTH** OCI Security List and host `iptables`.

The hard cloud plumbing is officially behind you! Let's launch the server stack in **[Chapter 4: Deploying the Server & Signing Into the WebUI](04-deploying-the-backend-and-webui.md)**.
