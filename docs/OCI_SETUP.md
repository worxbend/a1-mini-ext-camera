# OCI Setup Guide — `a1-mini-ext-camera`

This runbook covers the one-time Oracle Cloud Infrastructure (OCI) setup for running the ARM64 Docker Compose stack (`deploy/oci`) with **Oracle Object Storage** and **keyless Instance Principal authentication** within the **Always Free** tier.

---

## 1. Create a Private Object Storage Bucket

1. In OCI Console → **Storage → Buckets**, choose your compartment and click **Create Bucket**.
2. Settings:
   - **Bucket Name:** `a1cam-media` (or your preferred name)
   - **Default Storage Tier:** `Standard`
   - **Visibility:** **Private** (never enable public access — the backend serves authenticated same-origin HTTP Range requests)
   - **Object Versioning:** Leave disabled unless you explicitly budget for extra storage under the 20 GB Always Free cap.
3. Note your **Object Storage Namespace**, **Bucket Name**, and **Region Identifier** (e.g., `eu-frankfurt-1`).

> **Always Free Stewardship:** OCI Always Free provides **20 GB** combined Object Storage and **50,000 API requests/month**. `a1cam-backend` defaults to `A1CAM_STORAGE_QUOTA_GB=18` (2 GB safety buffer), stages intermediate timelapse JPEGs locally before uploading only final MP4/JPEG artifacts, and uses a same-origin Range proxy instead of minting PARs.

---

## 2. Configure Keyless Instance Principal Auth

Authorize the OCI ARM64 Compute Instance itself so **zero static OCI keys** are stored on the VM:

1. Copy your Compute Instance OCID (`ocid1.instance.oc1...`).
2. In **Identity & Security → Domains → Dynamic Groups** (or **Dynamic Groups** in non-domain tenancies), create dynamic group `a1cam-oci-vm`:
   ```text
   instance.id = 'ocid1.instance.oc1.<region>.<your-instance-ocid>'
   ```
3. In **Identity & Security → Policies**, create policy `a1cam-media-policy` in the bucket's compartment:
   ```text
   Allow dynamic-group a1cam-oci-vm to manage objects in compartment <your-compartment> where target.bucket.name='a1cam-media'
   Allow dynamic-group a1cam-oci-vm to read buckets in compartment <your-compartment> where target.bucket.name='a1cam-media'
   ```
4. Docker containers on the default bridge network reach OCI's Instance Metadata Service (`http://169.254.169.254/opc/v2/`) automatically via NAT unless blocked by custom host firewall rules.

---

## 3. Open Required Firewall Ports (VCN + Host OS)

Expose only these ports in your **OCI VCN Security List / NSG** *and* the VM's host firewall:

| Port / Proto | Purpose |
|---|---|
| `80/tcp` | Caddy ACME HTTP-01 certificate validation & HTTPS redirect |
| `443/tcp` & `443/udp` | Caddy HTTPS/HTTP3: WebUI, `/api/*`, `/ws/*`, `/agent/*`, `/whep/*`, `/hls/*` |
| `8189/udp` & `8189/tcp` | MediaMTX WebRTC ICE / SRTP media (UDP primary + ICE-TCP fallback) |
| `8890/udp` | MediaMTX AES-encrypted SRT ingest from Raspberry Pi Zero 2 W |

Do **not** expose `8080/tcp` (backend), `8554/tcp` (internal RTSP), `8888/tcp` (internal HLS), `8889/tcp` (internal WHEP), or `9997/tcp` (internal MediaMTX Control API).

### Important OCI Ubuntu Host Firewall Note

Default OCI Ubuntu images include an `iptables` `REJECT` rule in `INPUT` (`netfilter-persistent`) that drops traffic *even if* the OCI VCN Security List allows it (and before UFW rules if UFW is disabled). Open the required ports explicitly and persist them:

```bash
# Example for OCI Ubuntu images using netfilter-persistent / iptables:
sudo iptables -I INPUT 6 -m state --state NEW -p tcp --dport 80 -j ACCEPT
sudo iptables -I INPUT 6 -m state --state NEW -p tcp --dport 443 -j ACCEPT
sudo iptables -I INPUT 6 -m state --state NEW -p udp --dport 443 -j ACCEPT
sudo iptables -I INPUT 6 -m state --state NEW -p udp --dport 8189 -j ACCEPT
sudo iptables -I INPUT 6 -m state --state NEW -p tcp --dport 8189 -j ACCEPT
sudo iptables -I INPUT 6 -m state --state NEW -p udp --dport 8890 -j ACCEPT
sudo netfilter-persistent save
```

*(On Oracle Linux using `firewalld`, use `firewall-cmd --permanent --add-port=... && firewall-cmd --reload` instead.)*

---

## 4. Generate Secrets & Deploy the Stack

```bash
cd deploy/oci
cp .env.example .env

# Generate a strong 32-char AES passphrase for SRT transport encryption:
openssl rand -base64 24
# Edit .env: set A1CAM_DOMAIN, A1CAM_SRT_PASSPHRASE, A1CAM_OCI_NAMESPACE,
# A1CAM_OCI_BUCKET, and A1CAM_OCI_REGION.

docker compose up -d --build
docker compose logs -f
```
