# Installation & Deployment Guide — ZAHIR IT Support Centre (v24.0)

A complete guide for deploying the **Offline IT Operations Command Center** on Linux servers, configuring reverse proxies/firewalls, and running the standalone Windows portable executable on field laptops.

---

## 1. System Requirements

* **Server OS:** Debian 12/13, Ubuntu 22.04/24.04, or Proxmox LXC/VM (`x86_64` or `ARM64`)
* **Hardware:** 1 vCPU, 128 MB RAM, 2 GB disk space (the v24.0 databank with 10,000 validated playbooks across 152 domains needs ~51 MB for the compiled binary plus the JSON databank)
* **Network:** TCP port `8080` open on your local LAN (100% offline operation)
* **Portable Field Client:** Any Windows 10/11 PC or USB flash drive

---

## 2. Automated & Manual Installation Options

### Option A: Automated 1-Command Linux Server Install (v24.0)
```bash
# As root or with sudo
git clone https://github.com/zahirsa2619/tech-suuport.git
cd tech-suuport
git fetch --tags && git checkout v24.0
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

### Option D: Docker / Docker Compose (v24.0)
The included multi-stage `Dockerfile` builds a minimal `alpine:3.20` runtime image that runs as the unprivileged `troubleshooter` user, embeds the 10,000-playbook databank, and exposes a `HEALTHCHECK` against `/api/domains`.

The image refuses to start with an unset `ADMIN_PIN` or the built-in default `1234`. Compose reads the required variables from `.env`, so create one first:
```bash
# .env (repo root) — do NOT commit this file
ADMIN_PIN=choose-a-long-non-default-pin
ORG_NAME=IT Operations Command Center
ORG_TAGLINE=CompTIA Tech+ 6-Step Diagnostic Engine

# Quickest: docker compose (context = repo root)
docker compose up -d --build          # serves http://localhost:8080
```
Compose also declares a `troubleshooter-data` named volume mounted at `/app` so `tickets.json` and `backups/` survive container recreations. Plain docker must supply the PIN and its own volume:
```bash
# Or plain docker
docker build -t it-troubleshooter .
docker volume create troubleshooter-data
docker run -d --name it-troubleshooter \
  -e ADMIN_PIN=choose-a-long-non-default-pin \
  -p 8080:8080 --restart unless-stopped \
  -v troubleshooter-data:/app it-troubleshooter

# Verify
curl -s http://127.0.0.1:8080/api/domains | head -c 200
```
`databank.json` is embedded in the image and served as a fallback when none exists on disk, so the container runs with no seed file.

### Option E: Hardened Systemd Unit (v24.0)
A ready-made, hardened unit file ships in `deploy/it-troubleshooter.service`. It runs under an unprivileged user with `NoNewPrivileges=true`, `ProtectSystem=strict`, `ProtectHome=true`, `PrivateTmp=true`, and more, opening a single writable `ReadWritePaths` directory for `tickets.json`/`databank.json` via `StateDirectory=it-troubleshooter`.

The unit loads secrets from `EnvironmentFile=/etc/it-troubleshooter.env`. A template ships as `deploy/it-troubleshooter.env`; copy it, set a strong `ADMIN_PIN`, and tighten permissions before enabling the service.
```bash
# 1. Place the binary
sudo install -Dm0755 IT_Troubleshooter /opt/it-troubleshooter/IT_Troubleshooter

# 2. (One-time) create the unprivileged service user
sudo useradd --system --shell /usr/sbin/nologin troubleshooter

# 3. Install and secure the env file (set a strong NON-default ADMIN_PIN)
sudo install -m0644 deploy/it-troubleshooter.env /etc/it-troubleshooter.env
sudo chmod 0600 /etc/it-troubleshooter.env
sudo vi /etc/it-troubleshooter.env   # fill in ADMIN_PIN

# 4. Install and enable the unit
sudo install -m0644 deploy/it-troubleshooter.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now it-troubleshooter.service
systemctl status it-troubleshooter.service
```

### Option F: Homebrew (linuxbrew) — v24.0
The release Linux binary is wrapped by `packaging/homebrew/it-troubleshooter.rb`. The GitHub Actions release job stamps the real SHA-256 of the `IT_Troubleshooter` asset into a copy of the formula and attaches it as the `it-troubleshooter.rb` release asset — use that install-ready manifest rather than the templated in-repo copy:
```bash
brew install https://github.com/zahirsa2619/tech-suuport/releases/download/v24.0/it-troubleshooter.rb
# or, if you mirror the formula into your own tap:
brew tap zahirsa2619/homebrew-tech-suuport   # or `brew install ./packaging/homebrew/it-troubleshooter.rb`
brew install it-troubleshooter
it-troubleshooter   # serves http://127.0.0.1:8080
```

### Option G: Scoop (Windows) — v24.0
`packaging/scoop/it-troubleshooter.json` installs the portable Windows exe and auto-updates when a new `v$version` release tag is pushed. As with Homebrew, the release job attaches a hash-stamped `it-troubleshooter.json` asset; install from that so the checksum matches the v24.0 exe:
```powershell
scoop install https://github.com/zahirsa2619/tech-suuport/releases/download/v24.0/it-troubleshooter.json
# Launch "IT Troubleshooter" from the Start Menu, or run in a terminal
it_troubleshooter_portable.exe
```

---

## 3. Post-Install Configuration & Management

* **Systemd Service:** Option E installs the hardened `deploy/it-troubleshooter.service` (unprivileged user, `ProtectSystem=strict`, `ProtectHome=true`, `NoNewPrivileges=true`). Configure environment variables like `ADMIN_PIN` or `ORG_NAME` in the unit file and reload via `systemctl daemon-reload && systemctl restart it-troubleshooter.service`.
* **Firewall & Proxy:** Allow TCP port `8080` via `ufw allow 8080/tcp` or configure Nginx as a reverse proxy for port 80 access.
* **Service Commands:**
  * Status: `systemctl status it-troubleshooter.service`
  * Logs: `journalctl -u it-troubleshooter.service -f`
  * Update: `git pull origin main && ./install.sh`
* **Automated Tag Releases:** The GitHub Actions workflow also runs on `v*` tags. Pushing a tag cross-compiles `IT_Troubleshooter` (Linux) and `IT_Troubleshooter_Portable.exe` (Windows) with `-trimpath -ldflags="-s -w"` and uploads both as GitHub Release assets.
* **Reproducible Databank:** The 10,000-playbook `databank.json` is generated from the original 5,000 trees by `build_playbooks.py` (in the repo). Run it with a backup of `databank.json` present to regenerate companions deterministically.

---

## 4. HTTP API Reference (v24.0)

The v24.0 release keeps the v23.0 API surface (`severity` and `os` server-side filters, on top of the v22.0 server-driven Triage UI: 152-domain filter dropdown, debounced live search, and "Page N of M" pagination controls) fully backward compatible. All endpoints live under `http://<SERVER_IP>:8080`. Bookmarks and favorites in v24.0 are browser-local (localStorage) and require no API changes.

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
