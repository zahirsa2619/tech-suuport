# Installation & Deployment Guide — ZAHIR IT Support Centre (v23.0)

A complete guide for deploying the **Offline IT Operations Command Center** on Linux servers, configuring reverse proxies/firewalls, and running the standalone Windows portable executable on field laptops.

---

## 1. System Requirements

* **Server OS:** Debian 12/13, Ubuntu 22.04/24.04, or Proxmox LXC/VM (`x86_64` or `ARM64`)
* **Hardware:** 1 vCPU, 128 MB RAM, 2 GB disk space (the v23.0 databank with 10,000 validated playbooks across 152 domains needs ~51 MB for the compiled binary plus the JSON databank)
* **Network:** TCP port `8080` open on your local LAN (100% offline operation)
* **Portable Field Client:** Any Windows 10/11 PC or USB flash drive

---

## 2. Automated & Manual Installation Options

### Option A: Automated 1-Command Linux Server Install (v23.0)
```bash
# As root or with sudo
git clone https://github.com/zahirsa2619/tech-suuport.git
cd tech-suuport
git fetch --tags && git checkout v23.0
./install.sh
```
This script installs Go if missing, compiles the Linux binary and Windows portable executable with embedded playbooks, and sets up `/etc/systemd/system/it-troubleshooter.service` on port `8080`.

### Option B: Manual Build
```bash
git clone https://github.com/zahirsa2619/tech-suuport.git
cd tech-suuport
go build -ldflags="-s -w" -o IT_Troubleshooter .
GOOS=windows GOARCH=amd64 go build -ldflags="-s -w" -o IT_Troubleshooter_Portable.exe .
```

### Option C: Portable Windows Field Laptop / USB Mode
Download `IT_Troubleshooter_Portable.exe` from your server (`http://<SERVER_IP>:8080`) onto a USB stick or offline laptop and double-click to launch a local instance on `http://127.0.0.1:8080` with embedded playbooks.

---

## 3. Post-Install Configuration & Management

* **Systemd Service:** Configure environment variables like `ADMIN_PIN` or `ORG_NAME` in `/etc/systemd/system/it-troubleshooter.service` and reload via `systemctl daemon-reload && systemctl restart it-troubleshooter.service`.
* **Firewall & Proxy:** Allow TCP port `8080` via `ufw allow 8080/tcp` or configure Nginx as a reverse proxy for port 80 access.
* **Service Commands:**
  * Status: `systemctl status it-troubleshooter.service`
  * Logs: `journalctl -u it-troubleshooter.service -f`
  * Update: `git pull origin main && ./install.sh`
* **Automated Tag Releases:** The GitHub Actions workflow also runs on `v*` tags. Pushing a tag cross-compiles `IT_Troubleshooter` (Linux) and `IT_Troubleshooter_Portable.exe` (Windows) with `-trimpath -ldflags="-s -w"` and uploads both as GitHub Release assets.
* **Reproducible Databank:** The 10,000-playbook `databank.json` is generated from the original 5,000 trees by `build_playbooks.py` (in the repo). Run it with a backup of `databank.json` present to regenerate companions deterministically.

---

## 4. HTTP API Reference (v23.0)

The v23.0 release adds `severity` and `os` server-side filters on top of the v22.0 server-driven Triage UI (152-domain filter dropdown, debounced live search, and "Page N of M" pagination controls). All endpoints live under `http://<SERVER_IP>:8080`.

### `/api/databank`

Returns the full playbook encyclopedia as a JSON array of trees (10,000 playbooks). Omitting all query parameters returns the complete databank so existing clients keep working unchanged.

Query parameters (optional, combinable):

| Parameter  | Description |
|-----------|-------------|
| `category` | Exact, case-insensitive match on the playbook's domain/category |
| `severity` | Prefix match on the severity code (e.g. `P1` matches `P1-Critical`) |
| `os`       | Substring match on the OS family (e.g. `windows`, `linux`) |
| `q`        | Free-text search across symptom, category, id, keywords, tags, commands, and expected output |
| `page`     | 1-based page number; returns `PAGE_SIZE` (60) trees and sets the total-count headers |

`HEAD`/`GET` responses include:

| Header | Description |
|--------|-------------|
| `X-Total-Count` | Total number of playbooks after any `category`/`severity`/`os`/`q` filter |
| `X-Total-Pages` | Number of pages for the filtered result set |
| `ETag` + `Vary: Accept-Encoding` | Conditionally serve and, when the client sends `Accept-Encoding: gzip`, transparently `Content-Encoding: gzip` |

Examples:
```bash
# First page of 60 playbooks, showing totals for the full 10,000
curl -s http://<SERVER_IP>:8080/api/databank?page=1

# Last page (40 playbooks): page 167 at PAGE_SIZE = 60
curl -s http://<SERVER_IP>:8080/api/databank?page=167

# Filter by category and free-text search within it
curl -s "http://<SERVER_IP>:8080/api/databank?category=networking&q=bgp"

# Filter by severity prefix and OS family, then page the result
curl -s "http://<SERVER_IP>:8080/api/databank?severity=P1&os=windows&page=1"

# Confirm gzip + ETag on the full databank
curl -sI -H "Accept-Encoding: gzip" http://<SERVER_IP>:8080/api/databank
```

### `/api/domains`

Returns a JSON array of the 152 distinct playbook categories (domains) with the playbook count per domain, sorted by name. Example:
```json
[{"name":"Active Directory","count":50}, ...]
```
A matching `If-None-Match` request returns `304 Not Modified`; with `Accept-Encoding: gzip` the body is served `Content-Encoding: gzip`.
