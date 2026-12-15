ZAHIR IT Support Centre — Offline IT Operations Command Center (v36.0)

> **New Server Setup?** See the complete [Installation & Deployment Guide](INSTALL.md).

A fast, zero-dependency IT Troubleshooting, Field Dispatch & Ticketing Command Center built in pure Go (stdlib only) and grounded in the CompTIA Tech+ 6-Step Troubleshooting Methodology.
Designed to run 24/7 as a lightweight Linux web service (http://<SERVER_IP>:8080) — and now optionally exposed **online over HTTPS** — and cross-compiled into a single-file portable Windows executable (IT_Troubleshooter_Portable.exe) with 20,012 validated L1, L2, and L3 playbooks baked directly into the binary.

**v36.0** adds a **100% Local Offline Differential Diagnosis Engine** and a **"🩺 Guided Diagnosis (Ask Customer)" wizard**. Two new stateless, thread-safe, pure-Go endpoints — **`POST /api/diagnose/start`** and **`POST /api/diagnose/step`** — operate directly on the in-memory embedded 20,012-playbook databank with **zero external network calls, zero cloud AI, and zero CDN assets**. A technician types any symptom ("no display") and the engine collects every matching playbook via the existing `filterDatabank`/`symptomSynonyms` matcher (e.g. ~500 payloads), then eliminates the pool step-by-step with each customer `{question_id, answer}` ("yes"/"no" change the remaining set, "skip" leaves it unchanged), recording exact kept vs excluded counts at every step. An **information-gain question selector** evaluates a rich built-in library of clean, customer-facing diagnostic questions (mains power/LEDs, fans/POST, external display/cable swap, flashlight backlight test, OS family, network link/Wi-Fi, recent update, error-message-vs-freeze, peripheral/dock isolation, sound/print/boot checks) **plus dynamically extracted `step1_intake` / root-node questions**, and picks the unanswered question that splits the remaining candidates closest to 50/50, never asking a dead question that excludes zero payloads (done: `true` when ≤3 remain or no discriminative question remains). The frontend gains a prominent **"🩺 Guided Diagnosis (Ask Customer)"** button beside the triage search bar (and in the Ctrl+K palette and Wallboard Quick Operations Dock) that launches a self-contained inline-CSS/SVG/JS panel: a live candidate funnel header with a narrowing progress bar (e.g. `no display — 500 matching payloads → 260 remaining (240 excluded)`), a clear question card with **YES** (live kept/excluded preview), **NO** (live preview) and **Skip/Unknown**, an answered-question timeline with **↩ Undo Last**, and top remaining candidate playbooks with one-click **▶ Launch Playbook** that auto-copies the full customer Q&A trail into the active session's Live Audit &amp; Scratchpad. **IT_Troubleshooter_Portable.exe** now auto-signs in locally on `127.0.0.1` and offers a one-click **"Offline Field Mode (local sign-in)"** button on the login gate (`POST /api/auth/offline`), so a technician on a USB stick with zero internet is never stuck on a remote auth check. Everything remains **zero external Go dependencies** and fully **air-gapped**.

**v35.0** introduces a **full-screen Login Gate, per-technician credentials, and expertise-level driven access control**. The Technician Registry grows **Username, Password, Expertise Level (L1 / L2 / L3 / Admin) and Specialties**, and every existing deployment is migrated automatically on startup (the default `T-0000` admin account is seeded with username `admin` and the configured `ADMIN_PIN`, default `1234`, as its initial password). New **`POST /api/auth/login`**, **`GET /api/auth/me`** and **`POST /api/auth/logout`** endpoints issue an **expiring 24-hour session token** (`X-Session-Token`) issued as `X-Admin-Token` for admin-role operators, validate usernames or badge numbers against **constant-time salted SHA-256** password hashes, reject inactive accounts (403) and bad credentials (401), and log every `tech_login_success` / `tech_login_failed` / `tech_signout` to the audit trail with client IP and a reason code (never the password). The command console now renders behind a branded **full-screen login card** (ZAHIR IT Support Centre, username + password with show/hide toggle, error banner, and the TS @by Zahir Shah footer) until a session is verified — public client routes `#/book`, `#/chat?role=client` and `#/remote-client` stay accessible without signing in. Once signed in the top bar shows the operator's Full Name, Role and Expertise badge (L1 / L2 / L3 / Admin) with a one-click **Sign Out**; admin-only sidebar items (Technician Registry, Tree Editor, Import &amp; Branding) are hidden for non-admin technicians; each technician's expertise badge appears in the TechnRegistry, Onsite Calendar and Reassign/Escalate dropdowns; and an L1 technician opening a higher-tier playbook gets a one-click **Escalate to L2/L3** prompt. Write and admin endpoints (`/api/technicians` POST/DELETE, `/api/audit`, `/api/reconciliation`, `/api/reports`, `/api/databank` mutations) now enforce a valid session token (`role == "admin"` for admin-only routes) while `GET /api/health` and public booking/chat/remote flows stay open. Everything remains **zero external Go dependencies**.

**v34.0** adds **Symptom-First Master Diagnostic Trees** (`SYMPTOM-001`…`SYMPTOM-012`) driven by what the *user* reports — no display, frozen, dim, flicker, undetected dock, won't turn on, boot loop, slow & loud, no internet, no sound, printer offline, app crashing — each a deep branching root-cause isolation flow (power/standby LED → flashlight backlight test → monitor input → blind Win+P projection → BIOS/POST → Safe Mode/GPU reset) instead of hiding the cause behind the root detail. The embedded databank grows to exactly **20,012 playbooks across 152 categories**. **Smart Symptom Synonym Expansion** lets a technician search "no display" and automatically match "black screen / blank screen / no signal / monitor off / screen nothing", "frozen" match "hang / unresponsive / stuck / not responding", and "no internet" match "offline / dns / wifi"; when a `?q=` query is active the curated `SYMPTOM-*` master triage trees are ranked to the **top of the results** so the step-by-step diagnostic flow appears at position #1. The **Ctrl+K Command Palette** now performs a **200ms-debounced, AbortController-protected live search** over `GET /api/databank?q=…&page=1` so typing "no display" instantly lists the Master Symptom Tree and the top matching playbooks from the full 20,012-playbook server databank. Everything remains **zero external Go dependencies**.

**v33.2** expands the **Screen / Display & Graphics troubleshooting pack** from 12 to **40 curated playbooks** (`SCREEN-001`…`SCREEN-040`). The new `SCREEN-013…SCREEN-040` set spans the full spectrum of real-world display problems: LCD panel bleed vs external-GPU isolation, vertical/horizontal colored lines & eDP/LVDS ribbon checks, dead/stuck pixels & OLED/IPS image retention, touchscreen digitizer ghost touches & HID calibration, and a stuck lid magnetic Hall sensor. It adds Thunderbolt 3/4 & USB4 daisy-chain dropouts, KVM EDID loss on channel switch, Miracast/AirPlay/Chromecast wireless stutter & HDCP failure, projector HDCP blank/aspect lock, ultrawide 3440×1440/5120×1440 bandwidth & DSC caps, DP-to-HDMI directional adapters, monitor OSD lock & input auto-scan loops, USB-C PD brownout flicker, and corrupt/custom EDID override recovery. On the OS side it covers Windows `dwm.exe` memory leaks, hybrid iGPU/dGPU MUX issues, Color Filters/Night Light, and post-update black-screen-with-cursor; Apple Silicon external-display DSC, Sidecar/Universal Control; Linux Wayland fractional scaling & XWayland crashes, and NVIDIA/Nouveau black screens; plus VM console black screens, Citrix/Horizon multi-monitor DPI, Teams/Zoom/OBS black shares, Chrome/Edge GPU-process crashes, PCIe lane/speed downgrades, and GPU VRAM overheating artifacts. The embedded databank is regenerated to exactly **20,000 playbooks across 152 categories** with all 40 screen playbooks present (0 duplicate ids, canonical OS families, unique 6-step CompTIA Tech+ trees). Everything remains **zero external Go dependencies**.

**v33.1** adds an **admin-protected Delete Playbook** command and **one-click Discard** for parked jobs. The Tree Editor (`#/editor`) now shows a **Delete Playbook** button (admin-gated, confirmation-prompted) for existing playbooks that calls the new `DELETE /api/databank/{id}` endpoint — which is protected by `requireAdmin` (via `X-Admin-PIN` or `X-Admin-Token`), creates a timestamped backup in `./backups/` before writing the updated databank atomically, invalidates the databank cache, and appends a `playbook_deleted` event to the audit trail (404 is returned when the id is absent). The **Ctrl+K Command Palette** and the **Active Jobs** drawer now add a one-click **✕ Discard** button beside every parked/active `JOB-…` item (calling `event.stopPropagation()` so clicking ✕ does not resume the job), letting operators remove duplicate or finished jobs from `localStorage` and refreshing the list and badge count immediately. The embedded databank is regenerated to exactly **20,000 playbooks across 152 categories**, with the frozen-screen spreadsheets deduplicated and consolidated into the curated `SCREEN-001…SCREEN-040` pack. Everything remains **zero external Go dependencies**.

**v33.0** fixes the **top-left empty block** and ships the **Screen / Display / Graphics troubleshooting pack**. The left sidebar is now **hidden by default**: it is a full-height off-canvas drawer that slides in from the left when you click the appbar **hamburger** (desktop too) and closes via the ✕ padlock toggle or the **Esc** key, so the appbar and content container no longer reserve a fixed empty rail block at the top-left on load. The embedded databank is regenerated to exactly **20,000 playbooks across 152 categories**, now including a dedicated Screen/Display/Graphics pack (`SCREEN-001`…`SCREEN-040`): frozen Windows/Linux GUI and macOS beachball, black/blank screen at boot, external monitor no-signal, dock/DisplayLink no display, Flicker Freesync/G-Sync, `VIDEO_TDR_FAILURE`, DPI/blurry text, RDP/VDI black session, laptop backlight dim/off, tearing/artifacts/HDR — replacing duplicate companion entries and deduplicating the frozen-screen playbooks. Everything remains **zero external Go dependencies**.

**v32.1** is a layout & theme polish patch on the v32.0 app shell. **Daylight Clean** is now the first-load default template (fresh deployments start in the bright light theme instead of Midnight NOC), and the **top bar is streamlined**: the hamburger menu is always shown so the sidebar is one click away on every view, a single **Search playbooks…** clip-pill replaces the old Search/Command Palette button, and the **Download Windows .exe** action moves up into the top-right icon area (the redundant Import / Export Printable Book / Download toolbar buttons are cleared out, leaving a clean Operator bar). The **fixed left sidebar no longer overlaps or clips the brand header or the left edge of content cards** — both the top bar and the main container now offset correctly from the rail in desktop and collapsed modes. **Initial page load now respects `window.location.hash`**: opening `#/catalog` renders the **Playbook Triage Grid** and highlights **Playbook Triage** in the sidebar, while `#/wallboard` (or an empty hash) renders the **NOC Wallboard** and highlights **NOC Wallboard**. Everything remains **zero external Go dependencies**.

**v32.0** introduces a **Light-First UI redesign** with a zero-dependency, pure-SVG dashboard chart kit. The overcrowded horizontal header tabs move into a new **collapsible Left Navigation Sidebar** (seven-day collapsible with a hamburger mobile drawer), organized into four groups — **OPERATIONS**, **SUPPORT & FIELD**, **DIAGNOSTICS & TOOLS**, and **REPORTS & ADMIN** — with live count badges, icons, and one-click access to the Audit, Technician Registry, Tree Editor, and Import & Branding tools. A new **UI Templates** studio at `#/themes` ships four built-in templates — **Daylight Clean** (default light: `#f4f7fb` canvas / `#fff` cards / `#2563eb` accent), **Midnight NOC** (the classic dark emerald-cyan), **Compact Ops** (dense 8px corners), and **High Contrast** (large-type accessible) — each applied live via the `data-template` attribute and persisted to `its_ui_template` in `localStorage`, layered on top of the existing `noc-theme` toggle. Pure-SVG widgets (`svgDonutChart`, `svgBarTrendChart`, `svgSparkline`, `svgProgressList`) power the redesigned wallboard with dependency-free, resolution-independent charts. Everything remains **zero external Go dependencies**.

**v31.0** adds a **Monthly Reports & Technician Performance Dashboard** and hardens the **Technician Registry**. In the **Audit** tab (`#/audit`) a new **Monthly Reports** card now renders **Company Workload & Progress** plus **per-technician performance**, backed by a new `GET /api/reports?month=YYYY-MM|last|all` endpoint (`month` defaults to the current calendar month). KPI metrics tick (**Tickets, Resolved, Unresolved, Success %, On-site visits, Remote sessions, Escalations, Open, In progress, Techs active**) with **month-over-month deltas** against the previous period (green `+N` / red `−N`), a **Workflow breakdown** (count / resolved / success % per decision tree), and a sortable **Technician leaderboard** (click Jobs done, Name, etc.) with **CSV download** and **Print** exports. Registry hardening: **Add/Edit Technician** now pre-fills the next available Badge ID (`nextBadgeId` / `parseBadgeSuffix`), rejects **duplicate badges** server-side (409 "badge already in use") and in the form, and replaces the upstream `ensureAdmin` gate with an inline **Admin PIN** field that works with either a valid Admin PIN **or** an active session token. Admin verification (`POST /api/auth/verify`) now issues an expiring **admin session token** (`adminToken`, 24 h TTL, `X-Admin-Token`) so long administrator sessions persist across admin-gated calls. Everything remains **zero external Go dependencies**.

**v30.0** hardens the **Technician Sign-In / Add Technician modals** (reliable Close, Cancel, ✕ and backdrop/Esc dismissal, `type="button"` on all form buttons) and turns every authentication event into a first-class **audit record**: `/api/technicians/auth` now writes `tech_login_success` / `tech_login_failed` (with client IP via `CF-Connecting-IP`/`X-Forwarded-For`/`RemoteAddr` and reason codes `not_found` / `inactive_tech` / `invalid_pin` — the PIN is never logged) and `/api/technicians/signout` writes `tech_signout`. The **Remote Diagnostics** console (Remote tab) is richer: **Quick Diagnostic Packs** (Network / Storage / Performance / Security one-click command bundles), **live session notes** (editable textarea persisted server-side via new `PATCH /api/remote/session/{code}`, logged as `remote_notes`), **Convert to Ticket** (imports the session context into the ticketing queue), **Copy portal link** (one-click `#/remote/{code}` URL), **consent/state badges** (on-device connected, control consented, escalated, assigned) in the session table, and a collapsible **How-To Guide**. Everything remains **zero external Go dependencies**.

**v30.1** is a reliability/release patch: the UI's **modal close-and-cancel** invariants are now covered by the automated test suite, and the **HTML inline JavaScript** is validated with `node --check` (skipped cleanly when `node` is not on `PATH`). This guards every overlay (Technician Sign-In, Technician Registry, Add/Edit Technician, Branding, Keyboard Shortcuts, Reassign) against regressions that could leave a modal impossible to dismiss.

**v30.2** migrates every technician/registry/admin layer — **Technician Sign-In, Technician Registry, Add/Edit Technician, and the Admin PIN gate (`ensureAdmin`/`submitPin`)** — onto a dedicated persistent `#modal-layer`. Open/close are now O(1) `display` toggles that never rebuild or re-render the background page (wallboard/catalog stays intact underneath), so the modals respond **instantaneously (<100 ms, ~2–20 ms in headless Chromium)** with **zero console errors**. `closeAllModals` now closes `#modal-layer`, and a new `dismissAdminGate()` releases the pending admin callback cleanly. Completed the v30.2 target: re-released as `v30.2` with automated browser-level verification and the race-enabled test suite green.

**v29.0** adds a full **Technician Registry with PIN sign-in, job attribution & escalation, audit trails, and a live reconciliation/Audit dashboard**, plus native **Prometheus metrics**. Operators are now registered profiles (id, name, badge like `T-0001`, role, skills, email) with salted SHA-256 **PIN** hashes persisted in `technicians.json`; sign in from the app bar via `/api/technicians/auth` (id or badge + PIN) and the console tracks you with the `X-Tech-ID` header for shift start/end. Any ticket, booking, or remote session can be **Assigned** to a technician or **Escalated** (`/api/tickets/reassign`, `/api/bookings/reassign`, `/api/remote/reassign`) with an automatic audit-trail entry. A new **Audit** tab (`#/audit`, `/api/audit` JSON or `?format=csv`) and a reconciliation endpoint (`/api/reconciliation`) cross-reference tickets, bookings, remote sessions and shift state to show per-technician workload and unassigned work. `/metrics` exposes Prometheus text format (`its_requests_total`, `its_playbooks` 20000, `its_domains` 152, job gauges, and Go runtime telemetry). The audit log is bounded (`maxAuditEntries = 2000`) in `audit.json`. A default admin (`T-0000`, badge `T-0000`, role `manager`) is auto-seeded from `ADMIN_PIN` when the registry is empty. Everything remains **zero external Go dependencies**.

**v28.0** compresses the embedded playbook databank. The 20,000-playbook `databank.json` is now gzip-compressed into a **~2.8 MB `databank.json.gz`** that is embedded via `//go:embed` and decompressed lazily into memory (thread-safe, cached) on first use. The raw `databank.json` is no longer tracked in Git — only the compressed artifact ships — and the Linux binary drops to ~14 MB (was ~95 MB) while the portable Windows .exe shrinks accordingly (~4 MB). Runtime behavior is unchanged: a `databank.json` on disk still overrides the embedded default (served with ETags and gzip), and with no disk file the embedded compressed databank is decompressed on demand. `build_playbooks.py` now rewrites `databank.json.gz` alongside `databank.json` so both stay in sync.

**v27.0** adds a full **Remote Desktop Control** tier to the Remote Diagnostics agent: live **screen streaming** to the operator console plus consent-gated **mouse/keyboard control** and **two-way file transfer**. The on-device `agent.ps1` / `agent.sh` agents now capture a low-latency screen frame (Windows GDI JPEG on PowerShell, `scrot`/`import`/macOS `screencapture` on Bash) and upload it to `/api/remote/frame`, which the console displays on a live canvas. The operator can toggle **Enable mouse/kbd control** and, once the on-device user consents, move/click/double-click/right-click/scroll and type text; input events are queued (`/api/remote/input`, FIFO) and replayed on the target when enabled. Both directions support file transfer up to **25 MB per file** (80 MB/session): the operator can **Push File** to the target's `Downloads/IT_Support/` and view/collect agent uploads (screenshots, logs, patches). Every session's screen+input+file feature is gated behind a one-time on-device **[Y/N]** prompt with an instant **Ctrl+C kill-switch**; the state is independent of command-run consent. The **Playbook Runner** gained a **Push to Remote PC** button that sends any command step straight to the paired agent as a queued task. All of this remains **zero external Go dependencies**.

**v26.1** is a polish patch that fixes the **Live Chat** box so it can be **minimized to a compact pill** (with an unread-count badge when new messages arrive) and **fully closed** (which also shuts down the underlying SSE `EventSource` so no background streams are leaked). The chat header now has high-contrast **Minimize (—)** and **Close (×)** buttons, and pressing **Esc** minimizes an open chat or closes a minimized one without disturbing an active troubleshooting session. Opening chat via `#/chat` now falls back cleanly to the Wallboard when closed.

**v26.0** adds an **Online / HTTPS deployment tier**, **remote PC diagnostics & consent-gated fix running**, an **onsite booking calendar with alarms**, and **live chat + voice**. The server can now serve TLS directly (`TLS_CERT_FILE` + `TLS_KEY_FILE`), honor a public base URL and client token via `PUBLIC_URL` / `REQUIRE_CLIENT_TOKEN` / `CLIENT_TOKEN`, and ship with ready-made `deploy/Caddyfile` (automatic Let's Encrypt) and `deploy/cloudflared.yml` (Cloudflare Tunnel) configs terminating TLS and reverse-proxying to the app. The new **Remote Diagnostics** tab hands a one-time session code to any PC — a consent-gated PowerShell (`agent.ps1`) or Bash (`agent.sh`) agent polls for operator-approved diagnostic/fix commands, runs each (with the client clicking **Approve** or **Deny** per command), and streams results + machine OS / status back into the operator console. The **Calendar** tab schedules onsite visits with Reminder alarms that surface due bookings in-app. The **Chat & Voice** tab provides a WebRTC peer-to-peer voice link plus a text chat channel with live SSE streaming. All capabilities remain **zero external Go dependencies** and work fully offline on a LAN, with the online/HTTPS features being optional opt-in.

**v25.0** scaled the playbook library from 10,000 to 20,000 validated playbooks via `build_playbooks.py` (10,000 new structurally-valid companion trees embedded in `databank.json`, spanning the same 152 domains). Each companion varies its symptom, severity, OS family and per-node commands/expected output to add breadth, though diagnostic narratives draw from a shared template pool rather than being fully bespoke per tree. Every companion's `os_family` uses the canonical UI-filterable set (Windows, Linux & Unix, Virtualization & VDI, macOS & Mobile, Networking & Firewalls, Cloud, Containers & DevOps, Hardware & Peripherals). At `PAGE_SIZE = 60` the full 20,000-playbook library now spans **334 pages** (333 full pages plus a 20-item final page). The databank HTTP introspection buffer cap was raised to 128 MiB to accommodate the larger payloads.

**v24.0** adds **Bookmarks & Favorites** and **Keyboard Shortcuts** to the Triage UI, plus official **packaging** for Docker (multi-stage image + `docker-compose`), a hardened systemd unit, and a Homebrew formula / Scoop manifest for the release binary. Bookmarks lets an operator star any playbook card (★ / ☆, persisted locally in the browser) and instantly filter the grid to just favorited playbooks, or export the favorited set as JSON or Markdown. New keyboard shortcuts — `/` to focus search, `Esc` to clear/close, `←`/`→` to page results, `b` to toggle bookmarks, and `?` to open a cheat-sheet — sit alongside the existing `Ctrl/⌘+K`, `Y`/`N`, `1–4`, and `U` shortcuts, and are ignored while typing in a field.

**v23.0** doubled the on-disk playbook library from 5,000 to 10,000 (5,000 structurally-valid companion playbooks generated from the original trees by `build_playbooks.py` and embedded via `databank.json`), and added two new server-side databank filters — `?severity=` (e.g. `P1`) and `?os=` (e.g. `windows`) — alongside the existing `?category=`/`?q=` filters. The Triage UI gained one-click terminal command copy, one-click JSON / Markdown runbook export of the current filtered set, and a 3-tier filter bar (Category / Severity / OS Family). Release binaries are produced automatically: pushing a `v*` tag triggers the GitHub Actions `release` job, which cross-compiles and uploads both `IT_Troubleshooter` and `IT_Troubleshooter_Portable.exe` as release assets.

Core Capabilities

• 20,000 Validated Enterprise Playbooks across 152 Domains: Structured across L1 Helpdesk, L2 Systems & Network Admin, and L3 Principal Architect / SRE tiers covering Windows, Linux, Proxmox/VMware, Kubernetes, Networking/BGP/Firewalls, Active Directory, Cloud, Storage/SAN, Databases, macOS/MDM, VoIP/AV, Security/SOC, and Disaster Recovery. The v25.0 library quadruples the original 5,000 with structurally-valid companion playbooks (reproducible via `build_playbooks.py`).
• CompTIA Tech+ 6-Step Enforcement: Every diagnostic session walks operators through:
	1. Identify the Problem (intake checklist, recent changes, data backup verification)
	2. Establish a Theory of Probable Cause (obvious-first checks)
	3. Test the Theory to Determine the Cause (CLI commands + expected output hints)
	4. Establish a Plan of Action & Implement (remediation steps + auto-generated .ps1/.sh fix scripts)
	5. Verify Full System Functionality & Preventive Measures
	6. Document Findings, Actions & Outcomes (auto-logged to tickets.json + PDF export)
• 3-Column Interactive NOC Wallboard (#/wallboard): Real-time Bento dashboard with clickable domain coverage bars, semi-circular SVG telemetry gauges, L1/L2/L3 tier launchers, High-Priority P1 incident quick-launchers, live ticket/job queue, technician leaderboard, and inline network probe.
• Multi-Page Hash Routing & Multi-Job Park/Resume: Juggle multiple calls simultaneously—park an active diagnostic session, handle an urgent call, and resume at the exact node and scratchpad state (persisted in localStorage).
• Offline Field Dispatch & QR Code Sync: Print white-paper Field Dispatch Worksheets with embedded offline QR codes (GET /api/qr) for off-grid site repairs; scan the QR code upon return to jump straight to that playbook's Log Field Repair form.
• Physical Book Publisher: Export any tier (L1, L2, L3), category, or the entire 20,000-playbook encyclopedia as a print-ready book with a cover page, auto-generated table of contents, and chapter dividers.
• Pure Go Single-File Portability: Compiles to a single standalone Linux binary and a standalone Windows .exe (//go:embed databank.json.gz, the 20,000-playbook databank embedded compressed at ~2.8 MB and decompressed lazily at runtime) requiring zero external runtimes, databases, or internet access.
• Server-Driven Triage UI: The home grid renders playbooks directly from `/api/databank` using 152-domain filter dropdown, debounced live search, and "Page N of M" pagination controls (60 playbooks per page) with a "Searching…" status indicator. v23.0 adds a 3-tier Filter bar (Category / Severity / OS Family) so operators can narrow by `severity` (P1–P4) and OS family (`os`). Category, severity, OS, paging, and search are all served server-side.
• One-Click Command Copy + Runbook Export: Every terminal command block is copied to the clipboard with a single click. The grid's one-click `JSON` and `Runbook (MD)` buttons export the current filtered playbook set (full match set, not just the visible page) as downloadable JSON or a formatted Markdown runbook with intake steps, common diagnostics, and the full decision tree.
• Bookmarks & Favorites (v24.0): Star (★) any playbook card or open session to save it as a favorite, stored locally in the browser (`it_troubleshooter_bookmarks`). Toggle the `★ Bookmarked (N)` pill to filter the grid to favorites only, or export the favorited set as `Bookmarks JSON` / `Bookmarks MD` from the grid toolbar.
• Keyboard Shortcuts (v24.0): `/` focuses the search box (opens the Command Palette from other views), `Esc` clears/closes, `←`/`→` page through results, `b` toggles the bookmarks filter, and `?` opens an on-screen cheat-sheet — all alongside the existing `Ctrl/⌘+K`, `Y`/`N`, `1–4`, and `U` session shortcuts. Shortcuts are ignored while you type in any field.
• Multiple Packaging Options (v24.0): `Dockerfile` (multi-stage, non-root, hardened) with `docker-compose.yml`, a hardened systemd unit in `deploy/`, a Homebrew formula for linuxbrew (`packaging/homebrew/`), and a Scoop manifest for Windows (`packaging/scoop/`).
• Online & HTTPS Deployment (v26.0): Optionally serve TLS directly via `TLS_CERT_FILE` + `TLS_KEY_FILE`, set a public base URL with `PUBLIC_URL`, and lock every non-health API behind a shared client token with `REQUIRE_CLIENT_TOKEN` + `CLIENT_TOKEN`. Ship ready-made reverse-proxy configs (`deploy/Caddyfile` with automatic Let's Encrypt, `deploy/cloudflared.yml` with a named Cloudflare Tunnel) that terminate TLS and stream SSE chat without buffering. `effectivePublicURL` builds absolute links (QR codes, direct links) for the engineered remote-agent URL.
• Remote PC Diagnostics & Consent-Gated Fix Runner (v26.0): Generate a one-time session code in the **Remote** tab; download `agent.ps1` (Windows/PowerShell) or `agent.sh` (Linux/macOS/Bash) and run it on the target PC. The agent checks in, the operator queues approved diagnostic/fix commands, and each command is executed on the target **only after the client approves it** (Approve/Deny per command). The agent reports OS, last-seen heartbeat, command output, and exit status back into the operator console.
• Remote Desktop Control (v27.0): The Remote Diagnostics agent streams live screen frames to a console canvas, and — after the on-device user consents — the operator can control the mouse/keyboard (move, click, double-click, right-click, scroll, type) and push/download files. Input events queue via `/api/remote/input` and replay on the target when remote control is enabled; the on-device user keeps an instant **Ctrl+C kill-switch**.
• Onsite Booking Calendar (v26.0): Schedule onsite visits in the **Calendar** tab, set a reminder lead-time (`AlarmMin`), and have due bookings surface as an in-app alarm for the operator.
• Live Chat & Voice (v26.0): The **Chat & Voice** tab offers a WebRTC peer-to-peer voice link (via `/api/voice/signal` SDP offer/answer exchange and `/api/voice/poll`) plus a text chat channel (`/api/chat/send`, `/api/chat/recent`, and a live SSE `/api/chat/stream`). All still work on a LAN with no internet connection.
• GitHub Actions CI + Automated Tag Releases: `.github/workflows/ci.yml` lints (gofmt + go vet), runs the race-detector test suite (`go test -race -count=1`), and asserts cross-platform builds on every push to `main` and on pull requests. Pushing a `v*` tag additionally triggers the `release` job, which cross-compiles `IT_Troubleshooter` (Linux) and `IT_Troubleshooter_Portable.exe` (Windows) with `-trimpath -ldflags="-s -w"` and uploads both as GitHub Release assets with generated release notes.

Quick Start & Deployment


1. Linux Server Deployment (systemd Service)

The application runs as a background service listening on port 8080:
bash
# Build Linux server binary
gofmt -w main.go && go vet ./...
go build -ldflags="-s -w" -o IT_Troubleshooter .

# Cross-compile standalone Windows portable executable (20,000 playbooks embedded, compressed databank)
GOOS=windows GOARCH=amd64 go build -ldflags="-s -w" -o IT_Troubleshooter_Portable.exe .

# Manage the systemd service
sudo systemctl status it-troubleshooter.service
sudo systemctl restart it-troubleshooter.service
sudo journalctl -u it-troubleshooter.service -f
Use code with caution.

2. Configuration via Environment Variables (/etc/systemd/system/it-troubleshooter.service)


Variable	Default	Description
ADMIN_PIN
	1234	PIN required to unlock Tree Editor, Runbook Importer, Branding, and Remote Diagnostics admin views
ORG_NAME
	IT Operations Command Center	Organization title shown in header, worksheets, and printed books
ORG_TAGLINE
	CompTIA Tech+ 6-Step Diagnostic Engine	Subtitle displayed across reports and headers
PUBLIC_URL
	(empty)	Public base URL (e.g. https://support.example.com) baked into absolute links/QR codes; falls back to the request Host when unset
REQUIRE_CLIENT_TOKEN
	(off)	If "1"/true, every API request except /api/health must present the shared token (X-Client-Token header or ?token=)
CLIENT_TOKEN
	(empty)	The shared client token; if REQUIRE_CLIENT_TOKEN is on and this is blank, the token guard is disabled
TLS_CERT_FILE / TLS_KEY_FILE
	(empty)	When both are set, the server listens with HTTPS (ListenAndServeTLS) using the given PEM cert/key


2b. Docker (containerized deployment, v24.0)

```bash
# Build the multi-stage image and run with docker compose (port 8080)
docker compose up -d --build

# ... or build + run with plain docker
docker build -t it-troubleshooter .
docker run -d --name it-troubleshooter -p 8080:8080 --restart unless-stopped it-troubleshooter

# Health check hits the /api/domains endpoint
curl -s http://127.0.0.1:8080/api/domains | head -c 200
```
The image runs as the unprivileged `troubleshooter` user, serves the embedded 20,000-playbook databank, and exposes a `HEALTHCHECK` against `/api/domains`. The release binaries are also distributable via Homebrew (linuxbrew) via `packaging/homebrew/it-troubleshooter.rb` and via Scoop on Windows via `packaging/scoop/it-troubleshooter.json`.

2c. Online / HTTPS Deployment (v26.0)

After any of the options above, expose the app online and lock it down:

* Direct TLS (builtin): set `TLS_CERT_FILE=/path/fullchain.pem` and `TLS_KEY_FILE=/path/privkey.pem`. The server then uses `ListenAndServeTLS` and serves HTTPS directly.
* Caddy (automatic Let's Encrypt): copy `deploy/Caddyfile` into place and run Caddy. It obtains a certificate for your domain and reverse-proxies to `http://127.0.0.1:8080` with `flush_interval -1` so SSE chat events flush immediately.
* Cloudflare Tunnel: adjust `deploy/cloudflared.yml` (fill in your tunnel ID and credentials file) and run `cloudflared tunnel run`. It exposes `http://127.0.0.1:8080` through a named tunnel with an `http_status:404` fallback.

Then set `PUBLIC_URL=https://support.example.com` so absolute remote-agent links/QR codes use the real hostname, and — if the app is reachable beyond trusted staff — set `REQUIRE_CLIENT_TOKEN=1` with a shared `CLIENT_TOKEN`; every API request except `GET /api/health` must then present the token via the `X-Client-Token` header or `?token=`. The same variables pass through in `docker-compose.yml` and the systemd `deploy/it-troubleshooter.env`.

3. Field Engineer Portable Mode (Windows USB)

1. Click Download Windows .exe in the web UI toolbar (or download from http://<SERVER_IP>:8080/api/download/windows-exe).
2. Copy IT_Troubleshooter_Portable.exe onto a USB stick or offline laptop.
3. Double-click IT_Troubleshooter_Portable.exe—it automatically starts a local server on http://127.0.0.1:8080 and opens your browser with all 20,000 playbooks ready offline.

REST API (v26.0)

The v26.0 release keeps the v25.0 API surface fully backward compatible and adds the remote-diagnostics, bookings, chat, and voice endpoint families. Bookmarks and favorites are stored entirely in the browser (`localStorage`), so those need no API. When `REQUIRE_CLIENT_TOKEN=1` is set, every endpoint below except `/api/health` requires the shared token (`X-Client-Token` header or `?token=`).

* GET /api/databank?category=&severity=&os=&q=&page= — Full playbook encyclopedia as a JSON array (omit all params for the full 20,000). `category` filters by domain (case-insensitive exact match); `severity` filters by serverity prefix (e.g. `P1` matches `P1-Critical`); `os` filters by OS-family substring (e.g. `windows`, `linux`); `q` does free-text search (symptom, category, id, keywords, tags, commands, expected_output); and `page` returns 60 trees (1-based; out-of-range pages yield `[]`, with `PAGE_SIZE = 60` spanning 334 pages for the full library). Responses include `X-Total-Count` and `X-Total-Pages` describing the filtered result set, plus `ETag` / `Vary: Accept-Encoding` and transparent `Content-Encoding: gzip` when requested.
* GET /api/domains — The 152 distinct playbook domains with playbook counts per domain, sorted by name (`[{"name":"...","count":50}, ...]`). Served with `ETag` and gzip support; a matching `If-None-Match` returns `304 Not Modified`.
* ETag / Gzip — All API responses carry an `ETag` (SHA-256 of the body). With `Accept-Encoding: gzip` the body is served `Content-Encoding: gzip`; a matching `If-None-Match` gets `304 Not Modified`.
* Remote Diagnostics (v26.0) — `POST /api/remote/session` (create a session → `{code, public_url}`; also `GET` lists all), `DELETE /api/remote/session/{code}` (end) and `PATCH /api/remote/session/{code}` (update live session notes, v30.0, logged as `remote_notes`), `POST /api/remote/task` (queue an approved command list), `GET /api/remote/checkin?code=` (agent heartbeat), `GET /api/remote/poll?code=` (agent fetches the next queued command), `POST /api/remote/result` (agent reports output/exit), `POST /api/remote/deny` (agent rejects a command the client denied), `GET /api/remote/status` (admin, `X-Admin-PIN`; sessions + OS + last seen + commands done), `GET /api/remote/agent.ps1?code=` and `GET /api/remote/agent.sh?code=` (download the consent-gated agent script for that session).
* Remote Desktop Control (v27.0) — `POST /api/remote/frame?code=&width=&height=` (agent uploads a JPEG frame), `GET /api/remote/frame?code=` (streams the newest frame `image/jpeg` with `Cache-Control: no-store` and `X-Frame-Rev`/`X-Frame-Width`/`X-Frame-Height`), `GET`/`POST /api/remote/control?code=&allowed=&on=` (query/toggle on-device consent and live control), `POST /api/remote/input?code=` (`{events:[{type,x,y,key,text}]}`; queued only when control is on), `GET /api/remote/input?code=` (agent drains queued events FIFO), `POST /api/remote/file?code=&from=agent&name=` (upload, multipart or raw, ≤25 MB), `GET /api/remote/file?code=` (list metadata) and `GET /api/remote/file?code=&id=` (download).
* Onsite Bookings (v26.0) — `GET /api/bookings` (list), `POST /api/bookings` (create/update a `booking` with `title`, `start`, `end`, `location`, `alarm_min`), `DELETE /api/bookings?id=` (remove), `GET /api/bookings/alarms` (due reminders).
* Live Chat (v26.0) — `POST /api/chat/send` (`{text, operator}`), `GET /api/chat/recent` (message history), `GET /api/chat/stream` (SSE: `text/event-stream` with 20-second keep-alive).
* Voice (v26.0) — `POST /api/voice/signal` (`{session, sdp, kind}` WebRTC signaling), `GET /api/voice/poll?session=` (fetch the peer's SDP).
* GET /api/health — Liveness probe; exempt from the client-token guard.

Operator How-To Guide


1. Navigating the Command Center

• Return Home Anytime: Click the Organization Logo / Brand in the top-left corner from any screen to jump back to the 3-Column NOC Wallboard (#/wallboard).
• Spotlight Command Palette (Ctrl + K): Press Ctrl + K (or Cmd + K) from anywhere in the app to search across all 20,000 playbooks, resume parked jobs, or jump to tools using arrow keys + Enter.
• Keyboard Shortcuts (v24.0): Use `/` to jump into search (or open the palette from other views), `Esc` to clear/close, `←`/`→` to page the grid, `b` to toggle the bookmarks filter, and `?` (`Shift + /`) to view a full on-screen cheat-sheet.
• Theme Switcher: Click the Sun / Moon icon in the top-right header to toggle between Midnight NOC (dark wallboard) and Daylight Operations (light mode).
• Select Operator Profile: Choose your technician name in the operator selector bar so all completed tickets and leaderboard stats are credited automatically.

2. Running a Live Guided Troubleshooting Session

1. Find the Issue:
	• Click any Domain Bar, L1/L2/L3 Tier Tile, or P1 Critical Runbook directly on the Wallboard, OR
	• Open the Playbooks (20,000) tab (#/catalog) and type keywords, symptoms, or CLI commands (e.g., slow wifi, bsod, kubectl crashloop, kerberos). Search supports multi-word matching, hyphens/synonyms, and deep CLI command indexing.
2. Step 1 — Intake & Safety: Review the intake questions with the user and verify data backups before clicking Confirm Intake & Start Diagnosis.
3. Steps 2–4 — Diagnose & Remediate:
	• Follow the diagnostic prompt and click the one-click Copy icon on any terminal command block to paste it straight into your shell.
	• Answer using the buttons or Keyboard Shortcuts:
		• Y = YES
		• N = NO
		• 1 – 4 = Multi-Choice Options
		• U = Undo / Step Back (reverses an accidental click without losing prior notes)
	• Use the Live Session Audit & Scratchpad on the right to record findings or attach a Live Network Probe.
4. Steps 5 & 6 — Verify, Document & Export:
	• Confirm full system functionality at Step 5.
	• On the Step 6 completion screen:
		• Click Download Fix Script (.ps1 / .sh) to save an automated script of all commands used during the session.
		• If escalated, click Copy Escalation Handoff Packet to copy a structured Tier-2/Tier-3 handoff summary.
		• Click Print Full Diagnostic Report (PDF) to generate a clean, white-paper signed PDF transcript.

3. Filtering, One-Click Copy & Runbook Export on the Triage Grid

• Filter Bar: Use the Category / Severity / OS Family dropdowns on the home grid to narrow the library server-side (e.g. Severity = P1, OS Family = Windows). Filtering is reflected in the "Page N of M" controls and X-Total headers.
• One-Click Copy: Click the copy icon on any terminal command block to copy it to the clipboard in a single click—no selection needed.
• Export Current Filtered Set: Click the JSON or Runbook (MD) button above the grid to download the full set of playbooks matching the current filters (not just the visible page). The Markdown runbook includes each playbook's category, severity, OS family, support level, intake steps, common diagnostics, and the complete decision tree.
• Debounced Live Search: Type in the search box to instantly filter by symptom, category, id, keywords, tags, commands, or expected output.
• Bookmarks & Favorites (v24.0): Click the ★ on any playbook card (or while running a session) to save it as a favorite; it persists per-browser via localStorage. Use the `★ Bookmarked (N)` pill in the grid toolbar to show only favorites, and the `Bookmarks JSON` / `Bookmarks MD` buttons to export the favorited runbook set.
• Keyboard Shortcuts (v24.0): Press `/` to jump into the search box, `Esc` to clear/close, `←`/`→` to page the grid, `b` to toggle bookmarks, and `?` (`Shift + /`) to open an on-screen cheat-sheet. Shortcuts are ignored while typing in any field.

4. Juggling Multiple Calls (Park & Resume Jobs)

• If an urgent call arrives mid-diagnosis, click Park / Switch Job inside the workspace.
• Your session is saved automatically in Active Jobs in the top bar with its elapsed timer and current step (Step 3/6).
• Click Active Jobs anytime to resume a parked session right at the exact node and notes where you left off.

5. Offline Field Dispatch & QR Code Journal Sync

Use this workflow when repairing physical hardware in server rooms or remote sites with no laptop or network access:
1. Before Leaving (Pre-Print Paper Worksheet):
	• Find the playbook and click Field Sheet (#/worksheet/<ID>).
	• Click Print Field Worksheet (Ctrl + P). It prints a white-paper questionnaire with intake checkboxes, branch jump boxes (YES -> [N2]), CLI commands, lined measurement boxes, and a QR Code in the top-right corner.
2. On Site: Tick the branches you follow and write down readings, error codes, and parts replaced on the printed sheet.
3. Back at Base (Sync to System Journal):
	• Scan the QR Code on your paper sheet with your phone/scanner (or open #/field-log/<ID>).
	• Tick the nodes you followed on paper, enter the Site / Asset Tag, Parts Replaced, and Field Notes, and click Save to Ticket Journal.
	• If you discovered a brand-new fix on site, select Resolved - New Solution Discovered and click Promote New Solution to Permanent Library to add it to the 20,000-playbook database.

6. Using Built-In Diagnostic & Reference Tools

• Live Probe (#/probe): Run real-time DNS lookups, reachability checks, and TCP port scans (22, 80, 443, 445, 3389, etc.) against any internal host and attach results directly to your active ticket.
• IT Quick Reference (#/reference): Offline cheat sheets for common TCP/UDP ports, Windows BSOD & HTTP status codes, BIOS/UEFI POST beep/LED patterns, an IPv4 Subnet / VLSM Calculator, and a Base64 / URL / JWT Decoder.
• Ticket History & Analytics (#/tickets & #/analytics): Search past tickets, re-print any historical ticket to PDF, view resolution/escalation metrics, or export a CSV report for management.

7. Remote Diagnostics, Onsite Bookings & Live Chat (v26.0)

• Remote Desktop Control (#/remote, v27.0): Open a session and start the agent on the target PC. The console's **Remote Desktop Control** card streams the target's live screen; after the on-device user answers the **[Y/N]** consent prompt, enable **mouse/kbd control** to move/click/scroll and type on the target. **Push File** sends a patch/log up to 25 MB, and agent uploads appear in the **Session Log** card. On-device users press **Ctrl+C** for an instant kill-switch.
• Remote Diagnostics (#/remote): Click New Session to get a one-time session code (and a public link built from `PUBLIC_URL`). Have the technician on the remote PC open that link and download + run `agent.ps1` (Windows) or `agent.sh` (Linux/macOS). Back in the console, add enabled commands/fix steps to the queued job; each must be **Approved** by the remote user in the agent before it runs. The agent reports each command's output and exit code, and the console shows the machine's OS and last-seen heartbeat per session. In the **Playbook Runner**, any step's **Push to Remote PC** button sends that command straight to the paired agent as a queued task. Sign off the session with End Session.
• Onsite Bookings (#/calendar): Click to add an onsite visit (title, start/end, location) and set a reminder lead-time. Due reminders surface as an alarm so the operator is prompted in advance of the visit.
• Chat & Voice (#/chat): Open the tab on both the operator console and a remote browser. Click Connect Voice to exchange WebRTC signals via `/api/voice/signal` and establish a peer-to-peer audio channel; type messages that stream live over `/api/chat/stream` and persist in `/api/chat/recent`.

Administrator Guide (PIN-Protected)

Click Branding, Tree Editor, or Import Runbooks and enter your ADMIN_PIN (default 1234) to manage the knowledge base:
• Visual Tree Editor (#/editor): Create new L1/L2/L3 playbooks or edit existing nodes visually. Every save is graph-validated (checking for orphan nodes or broken links), backed up automatically to ./backups/, and committed to Git.
• Import Runbooks (JSON & Markdown): Drag and drop external .json playbook packs or standard vendor .md troubleshooting guides. The built-in parser converts Markdown headings and fenced ``` code blocks into valid CompTIA Tech+ trees with a live preview before importing.
• Export Printable Book: Generate a boundable white-paper PDF manual filtered by Support Tier (L1, L2, L3), Category, or the Full 20,000-Playbook Encyclopedia complete with cover page and table of contents.
• Custom Branding: Set your organization name, tagline, and header emblem text without recompiling.
