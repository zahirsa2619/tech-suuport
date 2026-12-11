ZAHIR IT Support Centre — Offline IT Operations Command Center (v22.0)

> **New Server Setup?** See the complete [Installation & Deployment Guide](INSTALL.md).

A fast, zero-dependency, 100% offline IT Troubleshooting, Field Dispatch & Ticketing Command Center built in pure Go (stdlib only) and grounded in the CompTIA Tech+ 6-Step Troubleshooting Methodology.
Designed to run 24/7 as a lightweight Linux web service (http://<SERVER_IP>:8080) and cross-compiled into a single-file portable Windows executable (IT_Troubleshooter_Portable.exe) with 5,000 validated L1, L2, and L3 playbooks baked directly into the binary.

**v22.0** introduces a server-driven Triage UI and full GitHub Actions CI. The home/triage grid now loads playbooks directly from `/api/databank` with a 152-domain filter dropdown, debounced live search, and "Page N of M" pagination controls (60 playbooks per page). CI runs `gofmt`, `go vet`, `go test -race`, and cross-platform build checks (Linux + Windows) on every push to `main` and on pull requests.

Core Capabilities

• 5,000 Validated Enterprise Playbooks across 152 Domains: Structured across L1 Helpdesk, L2 Systems & Network Admin, and L3 Principal Architect / SRE tiers covering Windows, Linux, Proxmox/VMware, Kubernetes, Networking/BGP/Firewalls, Active Directory, Cloud, Storage/SAN, Databases, macOS/MDM, VoIP/AV, Security/SOC, and Disaster Recovery.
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
• Physical Book Publisher: Export any tier (L1, L2, L3), category, or the entire 5,000-playbook encyclopedia as a print-ready book with a cover page, auto-generated table of contents, and chapter dividers.
• Pure Go Single-File Portability: Compiles to a ~11 MB standalone Linux binary and a standalone Windows .exe (//go:embed databank.json) requiring zero external runtimes, databases, or internet access.
• Server-Driven Triage UI: The home grid renders playbooks directly from `/api/databank` using a 152-domain filter dropdown, debounced live search, and "Page N of M" pagination controls (60 playbooks per page) with a "Searching…" status indicator. Category filtering, paging, and search are all served server-side.
• GitHub Actions CI: `.github/workflows/ci.yml` lints (gofmt + go vet), runs the race-detector test suite (`go test -race -count=1`), and asserts cross-platform builds on every push to `main` and on pull requests.

Quick Start & Deployment


1. Linux Server Deployment (systemd Service)

The application runs as a background service listening on port 8080:
bash
# Build Linux server binary
gofmt -w main.go && go vet ./...
go build -ldflags="-s -w" -o IT_Troubleshooter .

# Cross-compile standalone Windows portable executable (5,000 playbooks embedded)
GOOS=windows GOARCH=amd64 go build -ldflags="-s -w" -o IT_Troubleshooter_Portable.exe .

# Manage the systemd service
sudo systemctl status it-troubleshooter.service
sudo systemctl restart it-troubleshooter.service
sudo journalctl -u it-troubleshooter.service -f
Use code with caution.

2. Configuration via Environment Variables (/etc/systemd/system/it-troubleshooter.service)


Variable	Default	Description
ADMIN_PIN
	1234	PIN required to unlock Tree Editor, Runbook Importer, and Branding settings
ORG_NAME
	IT Operations Command Center	Organization title shown in header, worksheets, and printed books
ORG_TAGLINE
	CompTIA Tech+ 6-Step Diagnostic Engine	Subtitle displayed across reports and headers


3. Field Engineer Portable Mode (Windows USB)

1. Click Download Windows .exe in the web UI toolbar (or download from http://<SERVER_IP>:8080/api/download/windows-exe).
2. Copy IT_Troubleshooter_Portable.exe onto a USB stick or offline laptop.
3. Double-click IT_Troubleshooter_Portable.exe—it automatically starts a local server on http://127.0.0.1:8080 and opens your browser with all 5,000 playbooks ready offline.

REST API (v22.0)

The v22.0 release builds on the server-side filtering, pagination, and domain statistics introduced in v21.0, and now powers the new server-driven Triage UI (152-domain filter dropdown, debounced live search, and "Page N of M" pagination controls).

* GET /api/databank?category=&q=&page= — Full playbook encyclopedia as a JSON array (omit all params for the full 5,000). `category` filters by domain, `q` does free-text search (symptom, category, id, keywords, tags, commands, expected_output), and `page` returns 60 trees (1-based; out-of-range pages yield `[]`). Responses include `X-Total-Count` and `X-Total-Pages` describing the filtered result set, plus `ETag` / `Vary: Accept-Encoding` and transparent `Content-Encoding: gzip` when requested.
* GET /api/domains — The 152 distinct playbook domains with playbook counts per domain, sorted by name (`[{"name":"...","count":50}, ...]`). Served with `ETag` and gzip support; a matching `If-None-Match` returns `304 Not Modified`.
* ETag / Gzip — All API responses carry an `ETag` (SHA-256 of the body). With `Accept-Encoding: gzip` the body is served `Content-Encoding: gzip`; a matching `If-None-Match` gets `304 Not Modified`.

Operator How-To Guide


1. Navigating the Command Center

• Return Home Anytime: Click the Organization Logo / Brand in the top-left corner from any screen to jump back to the 3-Column NOC Wallboard (#/wallboard).
• Spotlight Command Palette (Ctrl + K): Press Ctrl + K (or Cmd + K) from anywhere in the app to search across all 5,000 playbooks, resume parked jobs, or jump to tools using arrow keys + Enter.
• Theme Switcher: Click the Sun / Moon icon in the top-right header to toggle between Midnight NOC (dark wallboard) and Daylight Operations (light mode).
• Select Operator Profile: Choose your technician name in the operator selector bar so all completed tickets and leaderboard stats are credited automatically.

2. Running a Live Guided Troubleshooting Session

1. Find the Issue:
	• Click any Domain Bar, L1/L2/L3 Tier Tile, or P1 Critical Runbook directly on the Wallboard, OR
	• Open the Playbooks (5,000) tab (#/catalog) and type keywords, symptoms, or CLI commands (e.g., slow wifi, bsod, kubectl crashloop, kerberos). Search supports multi-word matching, hyphens/synonyms, and deep CLI command indexing.
2. Step 1 — Intake & Safety: Review the intake questions with the user and verify data backups before clicking Confirm Intake & Start Diagnosis.
3. Steps 2–4 — Diagnose & Remediate:
	• Follow the diagnostic prompt and click Copy on any terminal command block to paste it into your shell.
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

3. Juggling Multiple Calls (Park & Resume Jobs)

• If an urgent call arrives mid-diagnosis, click Park / Switch Job inside the workspace.
• Your session is saved automatically in Active Jobs in the top bar with its elapsed timer and current step (Step 3/6).
• Click Active Jobs anytime to resume a parked session right at the exact node and notes where you left off.

4. Offline Field Dispatch & QR Code Journal Sync

Use this workflow when repairing physical hardware in server rooms or remote sites with no laptop or network access:
1. Before Leaving (Pre-Print Paper Worksheet):
	• Find the playbook and click Field Sheet (#/worksheet/<ID>).
	• Click Print Field Worksheet (Ctrl + P). It prints a white-paper questionnaire with intake checkboxes, branch jump boxes (YES -> [N2]), CLI commands, lined measurement boxes, and a QR Code in the top-right corner.
2. On Site: Tick the branches you follow and write down readings, error codes, and parts replaced on the printed sheet.
3. Back at Base (Sync to System Journal):
	• Scan the QR Code on your paper sheet with your phone/scanner (or open #/field-log/<ID>).
	• Tick the nodes you followed on paper, enter the Site / Asset Tag, Parts Replaced, and Field Notes, and click Save to Ticket Journal.
	• If you discovered a brand-new fix on site, select Resolved - New Solution Discovered and click Promote New Solution to Permanent Library to add it to the 5,000+ playbook database.

5. Using Built-In Diagnostic & Reference Tools

• Live Probe (#/probe): Run real-time DNS lookups, reachability checks, and TCP port scans (22, 80, 443, 445, 3389, etc.) against any internal host and attach results directly to your active ticket.
• IT Quick Reference (#/reference): Offline cheat sheets for common TCP/UDP ports, Windows BSOD & HTTP status codes, BIOS/UEFI POST beep/LED patterns, an IPv4 Subnet / VLSM Calculator, and a Base64 / URL / JWT Decoder.
• Ticket History & Analytics (#/tickets & #/analytics): Search past tickets, re-print any historical ticket to PDF, view resolution/escalation metrics, or export a CSV report for management.

Administrator Guide (PIN-Protected)

Click Branding, Tree Editor, or Import Runbooks and enter your ADMIN_PIN (default 1234) to manage the knowledge base:
• Visual Tree Editor (#/editor): Create new L1/L2/L3 playbooks or edit existing nodes visually. Every save is graph-validated (checking for orphan nodes or broken links), backed up automatically to ./backups/, and committed to Git.
• Import Runbooks (JSON & Markdown): Drag and drop external .json playbook packs or standard vendor .md troubleshooting guides. The built-in parser converts Markdown headings and fenced ``` code blocks into valid CompTIA Tech+ trees with a live preview before importing.
• Export Printable Book: Generate a boundable white-paper PDF manual filtered by Support Tier (L1, L2, L3), Category, or the Full 5,000-Playbook Encyclopedia complete with cover page and table of contents.
• Custom Branding: Set your organization name, tagline, and header emblem text without recompiling.
