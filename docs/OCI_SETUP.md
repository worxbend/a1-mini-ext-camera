# OCI Setup Guide — `a1-mini-ext-camera`

This runbook covers the one-time Oracle Cloud Infrastructure (OCI) setup for running the ARM64 Docker Compose stack (`deploy/oci`) with **Oracle Object Storage** and **keyless Instance Principal authentication** within the **Always Free** tier.

---

## 1. Create a Private Object Storage Bucket

1. In OCI Console → **Storage → Buckets**, choose your compartment and click **Create Bucket**.
2. Settings:
   - **Bucket Name:** `a1cam-media` (or your preferred name)
   - **Default Storage Tier:** `Standard`
   - **Visibility:** **Private** (never enable public access — the backend serves authenticated same-origin Range requests)
   - **Object Events / Versioning:** Leave disabled unless you explicitly budget for extra storage under the 20 GB Always Free cap.
3. Note your **Object Storage Namespace**, **Bucket Name**, and **Region Identifier** (e.g., `eu-frankfurt-1`).

*(Tip: Always Free includes **20 GB** combined Object Storage and **50,000 API requests/month**. The backend defaults `A1CAM_STORAGE_QUOTA_GB=18` to keep a 2 GB safety margin and stages intermediate timelapse JPEGs locally before uploading only final MP4/JPEG artifacts.)*

---

## 2. Configure Keyless Instance Principal Auth

Instead of storing static OCI API keys on your VM, authorize the OCI ARM64 Compute Instance itself:

1. Find your OCI Compute Instance OCID (`ocid1.instance.oc1...`).
2. In **Identity & Security → Domains → Dynamic Groups** (or **Dynamic Groups** in non-domain tenancies), create a dynamic group `a1cam-oci-vm` with matching rule:
   ```text
   instance.id = 'ocid1.instance.oc1.<region>.<your-instance-ocid>'
   ```
3. In **Identity & Security → Policies**, create a policy in the bucket's compartment (`a1cam-media-policy`):
   ```text
   Allow dynamic-group a1cam-oci-vm to manage objects in compartment <your-compartment> where target.bucket.name='a1cam-media'
   Allow dynamic-group a1cam-oci-vm to read buckets in compartment <your-compartment> where target.bucket.name='a1cam-media'
   ```
4. Inside Docker Compose, containers on the default bridge network can reach OCI's Instance Metadata Service (`http://169.254.169.254/opc/v2/`) automatically unless blocked by host firewall rules.

---

## 3. Open Required Firewall Ports (VCN + Host OS)

Expose only these four ports in your **OCI VCN Security List / NSG** *and* the VM's host firewall (`iptables`/`nftables`/`ufw`):

| Port / Proto | Purpose |
|---|---|
| `80/tcp` | Caddy ACME HTTP-01 certificate validation & redirect to HTTPS |
| `443/tcp` & `443/udp` | Caddy HTTPS/HTTP3: WebUI, `/api/*`, `/ws/*`, `/agent/*`, `/whep/*`, `/hls/*` |
| `8189/udp` | MediaMTX WebRTC ICE / SRTP media |
| `8890/udp` | MediaMTX encrypted SRT ingest from Raspberry Pi Zero 2 W |

Do **not** expose `8080/tcp` (backend), `8554/tcp` (internal RTSP), `8888/tcp` (internal HLS), or `8889/tcp` (internal WHEP) publicly.

---

## 4. Deploy the Stack

```bash
cd deploy/oci
cp .env.example .env
# Edit .env: set A1CAM_DOMAIN, A1CAM_OCI_NAMESPACE, A1CAM_OCI_BUCKET, A1CAM_OCI_REGION
docker compose up -d --build
docker compose logs -f
```
