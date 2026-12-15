# Installation & Deployment Guide — ZAHIR IT Support Centre (v36.0)

A complete guide for deploying the **IT Operations Command Center** on Linux servers, configuring reverse proxies/firewalls, exposing it **online over HTTPS (optional)**, and running the standalone Windows portable executable on field laptops.

> **v36.0 release highlights**
> * **100% Local Offline Differential Diagnosis Engine** — new stateless, thread-safe, pure-Go `POST /api/diagnose/start` and `POST /api/diagnose/step` endpoints operate directly on the in-memory embedded 20,012-playbook databank with **zero external network calls, zero cloud AI, and zero CDN assets**. A technician types a symptom and the engine collects every matching playbook via `filterDatabank`/`symptomSynonyms`, then eliminates the pool with each `{question_id, answer}` (yes / no / **skip** leaves candidates unchanged), recording exact kept vs excluded counts per step. An information-gain selector evaluates a built-in library of clean customer diagnostic questions plus dynamically extracted `step1_intake` / root-node questions, and picks the one that splits the remaining candidates closest to 50/50, never asking a dead question (done: `true` when ≤3 remain or no discriminative question remains).
> * **"🩺 Guided Diagnosis (Ask Customer)" wizard** — a prominent button beside the triage search bar (plus Ctrl+K palette and Wallboard Quick Operations Dock) launches a self-contained inline-CSS/SVG/JS panel: live candidate funnel header with narrowing progress bar (e.g. `no display — 500 → 260 remaining (240 excluded)`), a question card with **YES**/**NO** (live kept/excluded previews) and **Skip/Unknown**, an answered-question timeline with **↩ Undo Last**, and top remaining candidates with one-click **▶ Launch Playbook** that auto-copies the full Q&A trail into the active session's Live Audit &amp; Scratchpad. Zero `String.fromCharCode(96)`-safe template literals; no literal backticks in `htmlUI`.
> * **Offline Field Mode sign-in** — `IT_Troubleshooter_Portable.exe` auto-signs in locally on `127.0.0.1` and the login gate offers a one-click **"Offline Field Mode (local sign-in)"** button (`POST /api/auth/offline`) so a technician on a USB stick with zero internet is never stuck on a remote auth check.

> **v35.0 release highlights**
> * **Full-screen Login Gate & sessions** — the console renders behind a branded login card (ZAHIR IT Support Centre; username + password with show/hide toggle; error banner; TS @by Zahir Shah footer) until a valid session token is verified. New `POST /api/auth/login`, `GET /api/auth/me`, `POST /api/auth/logout` issue an **expiring 24-hour session token** (`X-Session-Token`, `X-Admin-Token` for admin role), validate username/badge against **constant-time salted SHA-256**, enforce 401 for bad credentials and 403 for inactive accounts, and audit `tech_login_success` / `tech_login_failed` / `tech_signout` with client IP + reason (never the password). Public client routes `#/book`, `#/chat?role=client` and `#/remote-client` stay accessible without signing in.
> * **Username / Password / Expertise in the Technician Registry** — technicians gain `username` (unique, case-insensitive), `password_hash` (salted SHA-256, never serialized in `GET /api/technicians`), `expertise_level` (L1 / L2 / L3 / Admin) and `specialties`. Existing deployments migrate on startup; the `T-0000` admin is seeded automatically with username `admin` and the configured `ADMIN_PIN` (default `1234`) as its initial password.
> * **Role & expertise-level UI** — the top bar shows the signed-in operator's Full Name, Role and Expertise badge (L1 / L2 / L3 / Admin) with one-click Sign Out; admin-only sidebar items (Technician Registry, Tree Editor, Import & Branding) hide for non-admins; expertise badges appear in the Technician Registry, Onsite Calendar and Reassign/Escalate dropdowns; an L1 technician opening a higher-tier playbook gets a one-click **Escalate to L2/L3** prompt.
> * **Session-gated protected routes** — `/api/technicians` POST/DELETE, `/api/audit`, `/api/reconciliation`, `/api/reports` and `/api/databank` mutations now require a valid `X-Session-Token` (and `role == "admin"` for admin-only routes) while `GET /api/health` and public booking/chat/remote flows stay open. Everything remains **zero external Go dependencies**.

> **v34.0 release highlights**
> * **Symptom-First Master Diagnostic Trees** — 12 new curated `SYMPTOM-001`…`SYMPTOM-012` deep root-cause isolation playbooks driven by what the user reports (no display, frozen, dim, flicker, undetected dock, won't turn on, boot loop, slow & loud, no internet, no sound, printer offline, app crashing). Each is a branching step-by-step diagnostic flow (e.g. SYMPTOM-001 walks power/standby LED → flashlight backlight test → monitor input → blind Win+P projection → BIOS/POST → Safe Mode/GPU reset). Databank grows to exactly **20,012 playbooks / 152 categories**.
> * **Smart Symptom Synonym Expansion** — searching "no display" matches "black screen / blank screen / no signal / monitor off / screen nothing"; "frozen" matches "hang / unresponsive / stuck / not responding"; "no internet" matches "offline / dns / wifi", and more. With a `?q=` query active, curated `SYMPTOM-*` master triage trees are ranked to the **top of search results** so the step-by-step flow appears at position #1.
> * **Live server search in Ctrl+K** — the Command Palette now issues a **200ms-debounced, AbortController-protected** search of `GET /api/databank?q=…&page=1` so typing "no display" immediately lists the Master Symptom Tree and top matching playbooks from the full 20,012-playbook server databank. Everything remains **zero external Go dependencies**.

> **v33.2 release highlights**
> * **Screen / Display & Graphics pack expanded to 40 playbooks** — extends the pack from 12 to 40 (`SCREEN-001`…`SCREEN-040`). `SCREEN-013…SCREEN-040` spans LCD panel bleed vs external-GPU isolation, vertical/horizontal colored lines & eDP/LVDS ribbon checks, dead/stuck pixels & OLED/IPS image retention, touchscreen digitizer ghost touches & HID calibration, stuck lid magnetic Hall sensor, Thunderbolt 3/4 & USB4 daisy-chain dropouts, KVM EDID loss on channel switch, Miracast/AirPlay/Chromecast stutter & HDCP failure, projector HDCP blank/aspect lock, ultrawide bandwidth & DSC caps, DP-to-HDMI adapters, monitor OSD lock & auto-scan loops, USB-C PD brownout flicker, and corrupt/custom EDID override recovery.
> * **OS / platform coverage** — Windows `dwm.exe` memory leaks, hybrid iGPU/dGPU MUX issues, Color Filters/Night Light, post-update black-screen-with-cursor; Apple Silicon external-display DSC and Sidecar/Universal Control; Linux Wayland fractional scaling & XWayland crashes, NVIDIA/Nouveau black screens; VM console black screens, Citrix/Horizon multi-monitor DPI, Teams/Zoom/OBS black shares, Chrome/Edge GPU-process crashes, PCIe lane/speed downgrades, GPU VRAM overheating artifacts.
> * **Databank regenerated** — exactly **20,000 playbooks / 152 categories** with all 40 screen playbooks present (0 duplicate ids, canonical OS families, unique 6-step CompTIA Tech+ trees); `databank.json` and `databank.json.gz` stay in sync. Everything remains **zero external Go dependencies**.

> **v33.1 release highlights**
> * **Admin-protected Delete Playbook** — `DELETE /api/databank/{id}`, admin-gated via `requireAdmin` (`X-Admin-PIN` or `X-Admin-Token`), makes a timestamped backup in `./backups/`, writes the updated databank atomically, invalidates the databank cache, and logs a `playbook_deleted` audit event (404 when the id is absent). The Tree Editor (`#/editor`) exposes a confirmation-prompted **Delete Playbook** button for existing playbooks.
> * **One-click Discard Parked Job (✕)** — the Ctrl+K Command Palette and the Active Jobs drawer add a **✕ Discard** button beside every parked/active `JOB-…` item (`event.stopPropagation()` so it never resumes the job), letting operators drop duplicate or finished jobs from `localStorage` and immediately refreshing the list and badge count.

> **v33.0 release highlights**
> * **Top-left empty block removed** — the off-canvas left sidebar no longer reserves a fixed empty rail at the top-left on load.
> * **Left sidebar hidden by default** — a full-height drawer that slides in from the left via the appbar **hamburger** and closes via the ✕ toggle or **Esc** key.
> * **Screen / Display / Graphics troubleshooting pack** — 12 curated playbooks (`SCREEN-001`…`SCREEN-012`) for frozen Windows/Linux/macOS GUIs, black/blank boot, no-signal / dock / DisplayLink, Flicker, `VIDEO_TDR_FAILURE`, DPI blur, RDP/VDI black sessions, backlight, and tearing/artifacts/HDR, plus duplicate frozen-screen playbook cleanup. Databank holds exactly **20,000 playbooks / 152 categories**.

> **v32.1 release highlights**
> * **Daylight Clean is now the default template** on first load, with a streamlined top bar (always-visible hamburger, a single **Search playbooks…** pill, and the **Download Windows .exe** action in the top-right; redundant toolbar buttons removed).
> * **Fixed left-rail clipping** — the fixed sidebar no longer overlaps the brand header or content cards in desktop or collapsed modes.
> * **Initial load respects the URL hash** — `#/catalog` opens and highlights the **Playbook Triage Grid**; `#/wallboard` / empty hash opens and highlights the **NOC Wallboard**.

> **v32.0 release highlights**
> * **Light-First UI redesign** — the header tab strip is replaced by a new **collapsible Left Navigation Sidebar** (hamburger mobile drawer included), organized into OPERATIONS / SUPPORT & FIELD / DIAGNOSTICS & TOOLS / REPORTS & ADMIN with live count badges.
> * **Pure-SVG dashboard charts** — dependency-free widgets (`svgDonutChart`, `svgBarTrendChart`, `svgSparkline`, `svgProgressList`) drive resolution-independent charts on the wallboard, with no external fonts or libraries.
> * **UI Templates studio (`#/themes`)** — four built-in templates apply instantly and persist per-browser: **Daylight Clean**, **Midnight NOC**, **Compact Ops**, and **High Contrast**, layered on the existing `noc-theme` toggle. Sidebar theme picks up on first load with no configuration needed.

---

## 1. System Requirements

* **Server OS:** Debian 12/13, Ubuntu 22.04/24.04, or Proxmox LXC/VM (`x86_64` or `ARM64`)
* **Hardware:** 1 vCPU, 256 MB RAM, 4 GB disk space (the 20,000 validated playbooks across 152 domains are embedded compressed as `databank.json.gz` (~2.8 MB) and lazily decompressed at runtime, producing a ~14 MB release binary)
* **Network:** TCP port `8080` open on your local LAN (100% offline operation)
* **Portable Field Client:** Any Windows 10/11 PC or USB flash drive

---

## 2. Automated & Manual Installation Options

### Option A: Automated 1-Command Linux Server Install (v25.0)
```bash
# As root or with sudo
git clone https://github.com/zahirsa2619/tech-suuport.git
cd tech-suuport
git fetch --tags && git checkout v25.0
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

### Option D: Docker / Docker Compose (v25.0)
The included multi-stage `Dockerfile` builds a minimal `alpine:3.20` runtime image that runs as the unprivileged `troubleshooter` user, embeds the 20,000-playbook databank, and exposes a `HEALTHCHECK` against `/api/domains`.

The image refuses to start with an unset `ADMIN_PIN` or the built-in default `1234`. Compose reads the required variables from `.env`, so create one first:
```bash
# .env (repo root) — do NOT commit this file
ADMIN_PIN=choose-a-long-non-default-pin
ORG_NAME=IT Operations Command Center
ORG_TAGLINE=CompTIA Tech+ 6-Step Diagnostic Engine

# Quickest: docker compose (context = repo root)
docker compose up -d --build          # serves http://localhost:8080
```
Compose also declares a `troubleshooter-data` named volume mounted at `/app` so `tickets.json`, `technicians.json`, `audit.json`, `bookings.json`, and `backups/` survive container recreations. Plain docker must supply the PIN and its own volume:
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
The compressed `databank.json.gz` (~2.8 MB) is embedded in the image and decompressed lazily as the runtime fallback when no `databank.json` exists on disk, so the container runs with no seed file. A `databank.json` dropped on disk still overrides the embedded databank.

### Option E: Hardened Systemd Unit (v25.0)
A ready-made, hardened unit file ships in `deploy/it-troubleshooter.service`. It runs under an unprivileged user with `NoNewPrivileges=true`, `ProtectSystem=strict`, `ProtectHome=true`, `PrivateTmp=true`, and more, opening a single writable `ReadWritePaths` directory for `tickets.json`, `technicians.json`, `audit.json`, `bookings.json`, and `databank.json` via `StateDirectory=it-troubleshooter`.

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

### Option F: Homebrew (linuxbrew) — v25.0
The release Linux binary is wrapped by `packaging/homebrew/it-troubleshooter.rb`. The GitHub Actions release job stamps the real SHA-256 of the `IT_Troubleshooter` asset into a copy of the formula and attaches it as the `it-troubleshooter.rb` release asset — use that install-ready manifest rather than the templated in-repo copy:
```bash
brew install https://github.com/zahirsa2619/tech-suuport/releases/download/v25.0/it-troubleshooter.rb
# or, if you mirror the formula into your own tap:
brew tap zahirsa2619/homebrew-tech-suuport   # or `brew install ./packaging/homebrew/it-troubleshooter.rb`
brew install it-troubleshooter
it-troubleshooter   # serves http://127.0.0.1:8080
```

### Option G: Scoop (Windows) — v25.0
`packaging/scoop/it-troubleshooter.json` installs the portable Windows exe and auto-updates when a new `v$version` release tag is pushed. As with Homebrew, the release job attaches a hash-stamped `it-troubleshooter.json` asset; install from that so the checksum matches the v25.0 exe:
```powershell
scoop install https://github.com/zahirsa2619/tech-suuport/releases/download/v25.0/it-troubleshooter.json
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
* **Reproducible Databank:** The 20,000-playbook `databank.json` is generated from the original 5,000 trees by `build_playbooks.py` (in the repo), which also rewrites the compressed `databank.json.gz` it embeds. Run it with a backup of `databank.json` present to regenerate companions deterministically.

### Option H: Online / HTTPS Exposure (v26.0)

The app is fully LAN-capable on port `8080`, but can be exposed online for remote technicians. Pick one of three TLS/termination strategies:

1. **Direct TLS (builtin):** set `TLS_CERT_FILE=/etc/letsencrypt/live/support.example.com/fullchain.pem` and `TLS_KEY_FILE=.../privkey.pem` in the systemd or compose env. The server then starts with `ListenAndServeTLS` and speaks HTTPS directly on `8080`.
2. **Caddy (automatic Let's Encrypt):** put `deploy/Caddyfile` in place and run Caddy as a system service. It obtains/renews a certificate for your domain automatically and reverse-proxies to the app with `flush_interval -1` so SSE chat events stream immediately (not buffered). It also sets HSTS.
3. **Cloudflare Tunnel:** edit `deploy/cloudflared.yml` with your tunnel ID and credentials file path, then run `cloudflared tunnel run`. This NATs through Cloudflare with an `http_status: 404` fallback origin — no inbound firewall ports required.

After exposing the app, set `PUBLIC_URL=https://support.example.com` so absolute links and QR codes (remote session links, bookings, etc.) use the real public hostname. If the endpoint must be restricted to known clients, set `REQUIRE_CLIENT_TOKEN=1` and a strong shared `CLIENT_TOKEN`; every API request except `GET /api/health` must then include it as `X-Client-Token` or `?token=`.

---

## 4. HTTP API Reference (v26.0)

The v26.0 release keeps the v25.0 API surface fully backward compatible (`severity` and `os` server-side filters, 152-domain filter dropdown, debounced live search, "Page N of M" pagination) and adds the remote-diagnostics, bookings, chat, and voice endpoint families described below. All endpoints live under `http://<SERVER_IP>:8080`. Bookmarks and favorites are browser-local (localStorage) and require no API changes. When `REQUIRE_CLIENT_TOKEN=1` is set, only `GET /api/health` is exempt from the token guard.

### `/api/databank`

Returns the full playbook encyclopedia as a JSON array of trees (20,000 playbooks). Omitting all query parameters returns the complete databank so existing clients keep working unchanged.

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
# First page of 60 playbooks, showing totals for the full 20,000
curl -s http://<SERVER_IP>:8080/api/databank?page=1

# Last page (20 playbooks): page 334 at PAGE_SIZE = 60
curl -s http://<SERVER_IP>:8080/api/databank?page=334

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

### `/api/health`

Liveness probe returning 200 with JSON status; exempt from the client-token guard.

---

## 5. v26.0 New Endpoint Families

### Remote Diagnostics (consent-gated fix runner)

| Method | Path | Description |
|--------|------|-------------|
| POST | `/api/remote/session` | Create a one-time session → `{"code": "...", "public_url": "..."}`; the body may carry an optional `notes`. |
| GET | `/api/remote/session` | List all sessions. |
| DELETE | `/api/remote/session/{code}` | End a session (server‑side `rs.end`). |
| PATCH | `/api/remote/session/{code}` | (v30.0) Update live session notes: `{"notes": "..."}`; recorded as a `remote_notes` audit event. |
| POST | `/api/remote/task` | Queue commands against a session: `{"session": "<code>", "title": "...", "commands": ["cmd1", ...]}`. Empty command lists are rejected. |
| GET | `/api/remote/checkin?code=` | Agent heartbeat; returns session validity and stats. |
| GET | `/api/remote/poll?code=` | Agent fetches the next queued command `{"command_id": "...", "command": "..."}`. |
| POST | `/api/remote/result` | Agent reports a result: `{"code", "command_id", "result", "status"}`. |
| POST | `/api/remote/deny` | Agent reports a command the remote user denied. |
| GET | `/api/remote/status` | Admin list; requires `X-Admin-PIN`. Returns sessions with OS, last‑seen, commands done. |
| GET | `/api/remote/agent.ps1?code=` | Download the PowerShell agent for a session. |
| GET | `/api/remote/agent.sh?code=` | Download the Bash agent for a session. |

The agent polls every 3 s. On Windows it runs each command via `powershell -Command <cmd>`; on Linux/macOS via the shell. Every queued command only runs after the remote user approves it on the agent's own console.

### Onsite Bookings

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/bookings` | List bookings: `{"bookings": [...]}`. |
| POST | `/api/bookings` | Create/update a booking `{title, start, end, location, alarm_min}`. |
| DELETE | `/api/bookings?id=` | Delete a booking by its ID. |
| GET | `/api/bookings/alarms` | Return bookings whose reminder window has passed (and not yet alerted). |

### Live Chat & Voice

| Method | Path | Description |
|--------|------|-------------|
| POST | `/api/chat/send` | Append a chat message: `{"text", "operator"}`. Blank text is rejected (400). |
| GET | `/api/chat/recent` | Recent message history. |
| GET | `/api/chat/stream` | Server‑Sent‑Events stream (`text/event-stream`) of new messages with 20 s keep‑alive. |
| POST | `/api/voice/signal` | Store a WebRTC SDP offer/answer: `{"session", "sdp", "kind"}`. |
| GET | `/api/voice/poll?session=` | Fetch the peer's stored SDP for a session. |

## 5b. v27.0 Remote Desktop Control (screen streaming, input replay, file transfer)

v27.0 extends the Remote Diagnostics agent with a live screen view, consent-gated mouse/keyboard control, and two-way file transfer. The agent uploads a JPEG frame periodically; the operator console streams it to a canvas and can, after the on-device user consents, queue mouse/keyboard/scroll/text input that the agent replays. Files move in both directions (≤25 MB each, 80 MB/session budget in memory). All of it stays behind the one-time on-device **[Y/N]** prompt and an instant **Ctrl+C kill-switch**.

| Method | Endpoint | Purpose |
|--------|----------|---------|
| POST | `/api/remote/frame?code=&width=&height=` | Agent uploads the latest screen frame (raw JPEG body). |
| GET | `/api/remote/frame?code=` | Operator fetches the newest frame → `image/jpeg`, `Cache-Control: no-store`, `X-Frame-Rev`/`X-Frame-Width`/`X-Frame-Height`. |
| GET | `/api/remote/control?code=` | Query `{"allowed":bool,"control_on":bool,...}` for a session. |
| POST | `/api/remote/control?code=&allowed=&on=` | Agent reports on-device consent (`allowed=1`); operator/agent toggle live control (`on=1`). |
| POST | `/api/remote/input?code=` | Operator queues events `{"events":[{"type":"move"\|"click"\|"dblclick"\|"rclick"\|"scroll"\|"key"\|"text","x","y","key","text"}]}`; queued only when control is on. |
| GET | `/api/remote/input?code=` | Agent drains queued input events FIFO. |
| POST | `/api/remote/file?code=&from=agent&name=` | Upload a file to the session (multipart, or raw body for agent uploads). |
| GET | `/api/remote/file?code=` | List file metadata (payloads omitted). |
| GET | `/api/remote/file?code=&id=` | Download a stored file by id. |

The agent prompts once at start: **Allow operator to view screen and control mouse/keyboard? [Y/N]** — independent of command-run consent. Answering no disables streaming/control; pressing **Ctrl+C** at any time instantly kills remote control. The Playbook Runner's **Push to Remote PC** button posts the selected step to `POST /api/remote/task` for the paired session.

Example streaming/control flow:
```bash
code=$(curl -s -X POST http://<SERVER_IP>:8080/api/remote/session -d '{}' | python3 -c 'import sys,json;print(json.load(sys.stdin)["code"])')

# Agent uploads a 1280x720 JPEG frame
curl -s -X POST "http://<SERVER_IP>:8080/api/remote/frame?code=$code&width=1280&height=720" --data-binary @frame.jpg

# On-device user consents, then operator enables control
curl -s -X POST "http://<SERVER_IP>:8080/api/remote/control?code=$code&allowed=1"
curl -s -X POST "http://<SERVER_IP>:8080/api/remote/control?code=$code&on=1"

# Operator queues a click at (640,360); agent drains and replays it
curl -s -X POST "http://<SERVER_IP>:8080/api/remote/input?code=$code" \
  -H 'Content-Type: application/json' \
  -d '{"events":[{"type":"move","x":640,"y":360},{"type":"click","x":640,"y":360}]}'
curl -s "http://<SERVER_IP>:8080/api/remote/input?code=$code"

# Operator pushes a patch (multipart); agent may upload a screenshot
curl -s -X POST "http://<SERVER_IP>:8080/api/remote/file?code=$code" -F "file=@fix.ps1"
curl -s -X POST "http://<SERVER_IP>:8080/api/remote/file?code=$code&from=agent&name=screen.png" --data-binary @screen.png
```

Example remote-diagnostics flow:
```bash
# Operator creates a session
code=$(curl -s -X POST http://<SERVER_IP>:8080/api/remote/session -d '{}' | python3 -c 'import sys,json;print(json.load(sys.stdin)["code"])')

# Operator queues approved commands
curl -s -X POST http://<SERVER_IP>:8080/api/remote/task \
  -H 'Content-Type: application/json' \
  -d "{\"session\":\"$code\",\"title\":\"Diagnose\",\"commands\":[\"ipconfig /all\",\"ping gateway\"]}"

# (Agents download agent.ps1 or agent.sh with ?code=$code and run them;
#  each command waits for remote approval, then reports via /poll + /result)
```
Set `PUBLIC_URL` so `public_url` in the create response points at the real hostname for use in an emailed/QR link.

## 5c. v31.0 Monthly Reports & Technician Performance Dashboard

v31.0 ships a **Monthly Reports** card in the **Audit** tab (`#/audit`) showing **Company Workload & Progress** plus **per-technician performance**, backed by a new endpoint:

| Method | Endpoint | Purpose |
|--------|----------|---------|
| GET | `/api/reports?month=YYYY-MM` | Monthly report for the given calendar month. `month` also accepts `last` (previous calendar month) or `all` (all time); when omitted it defaults to the current calendar month. |

### Response shape

Returns `monthReport` JSON:

* `ok` (bool), `month` (e.g. `"2026-11"`, `"all"`), `label` (e.g. `"Nov 2026"`), `period`.
* `summary` — Company KPI: `tickets_total`, `resolved`, `unresolved`, `success_pct`, `avg_close_min`, `remote_sessions`, `on_site_visits`, `escalations`, `open`, `in_progress`, `techs_active`.
* `previous` — the same shape for the immediately preceding period, enabling **month-over-month deltas** (nullable for `month=all`).
* `workflows` — per decision-tree rows: `tree_id`, `count`, `resolved`, `success_pct`.
* `technicians` — sortable leaderboard rows: `id`, `badge`, `name`, `role`, `jobs_done`, `successful`, `success_pct`, `tickets`, `resolved`, `remote_jobs`, `on_site_jobs`, `escalations`, `avg_close_min`, `workflows`.

In the UI the KPI cards tick **month-over-month deltas** (green `+N` / red `−N` vs the prior period), a **Workflow breakdown** table lists counts / resolved / success % per tree, and the **Technician leaderboard** is sortable (click column headers). The card provides **CSV download** (`monthly-report-<period>.csv`) and **Print** exports.

Example:
```bash
curl -s "http://<SERVER_IP>:8080/api/reports?month=all"
# -> {"ok":true,"month":"all","label":"All Time","period":"all","summary":{...},"previous":null,"workflows":[...],"technicians":[...]}
```
