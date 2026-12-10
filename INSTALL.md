# Installation & Deployment Guide — ZAHIR IT Support Centre (v20.0)

A complete guide for deploying the **Offline IT Operations Command Center** on Linux servers, configuring reverse proxies/firewalls, and running the standalone Windows portable executable on field laptops.

---

## 1. System Requirements

* **Server OS:** Debian 12/13, Ubuntu 22.04/24.04, or Proxmox LXC/VM (`x86_64` or `ARM64`)
* **Hardware:** 1 vCPU, 128 MB RAM, 100 MB disk space (the v20.0 databank with 5,000 embedded playbooks needs ~45 MB for the compiled binary plus the JSON databank)
* **Network:** TCP port `8080` open on your local LAN (100% offline operation)
* **Portable Field Client:** Any Windows 10/11 PC or USB flash drive

---

## 2. Automated & Manual Installation Options

### Option A: Automated 1-Command Linux Server Install
```bash
# As root or with sudo
git clone https://github.com /opt/tech-suuport
cd /opt/tech-suuport
./install.sh
```
This script installs Go if missing, compiles the Linux binary and Windows portable executable with embedded playbooks, and sets up `/etc/systemd/system/it-troubleshooter.service` on port `8080`.

### Option B: Manual Build
```bash
git clone https://github.com /opt/tech-suuport
cd /opt/tech-suuport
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
