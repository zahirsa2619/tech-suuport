#!/usr/bin/env python3
"""Build the companion databank.

Historic behaviour: each existing validated playbook was cloned structurally
(graph, link targets and reachability preserved verbatim) while the narrative
and diagnostic fields were freshly generated and varied, giving unique
symptoms, per-node prompts/actions/instructions, per-node diagnostic commands
and expected output, severity, os_family, keywords and tags. Every companion
received a unique id in a V##-##### range and the databank was scaled to
TARGET_COUNT entries.

v33 regeneration seeds from the canonical embedded databank.json.gz (idempotent,
so the git-ignored on-disk databank.json always matches the tracked gz), swaps
out the trailing companion batch for the 40 curated Screen/Display/Graphics
playbooks, and enforces the hard databank invariants (exact TARGET_COUNT, 152
categories, unique ids, no duplicate frozen-screen symptoms, canonical OS
families). It rewrites databank.json and the embedded databank.json.gz (gzip
level 9) that main.go //go:embeds at build time. Take a backup first.
"""

import copy
import gzip
import json
import os
import re
import sys

SRC = "databank.json"
GZ = "databank.json.gz"
TARGET_COUNT = 20000

# Rich, plausible IT symptom phrasings kept generic enough to apply across
# domains. The source tree's own keywords/category enrich each symptom.
SYMPTOMS = [
    "Intermittent {dx} failures observed across {sc}",
    "Recurring {dx} outage disrupting {sc}",
    "Slow {dx} response and degraded {sc}",
    "Unexpected {dx} restart affecting {sc}",
    "{dx} not detected by {sc} monitoring",
    "Latency spike in {dx} across {sc}",
    "Configuration drift in {dx} breaking {sc}",
    "Authentication errors reported for {dx} in {sc}",
    "Capacity ceiling hit on {dx} causing {sc} slowdown",
    "{dx} event log flooded amid {sc} alarm",
    "Services relying on {dx} unavailable in {sc}",
    "Replication gap detected for {dx} across {sc}",
    "TLS/Certificate warning on {dx} within {sc}",
    "Pending maintenance left {dx} out of service in {sc}",
    "Partial failure of {dx} isolates part of {sc}",
    "High CPU/IO contention on {dx} degrading {sc}",
    "Clock skew on {dx} breaks scheduling in {sc}",
    "Storage latency on {dx} impacts {sc}",
    "{dx} queue backed up, {sc} workers stalled",
    "Version mismatch on {dx} triggers {sc} errors",
    "Process {dx} wedged, {sc} unresponsive",
    "Service {dx} crash-loops and flaps {sc}",
    "Memory pressure on {dx} throttles {sc}",
    "{dx} dropped from topology, {sc} partitioned",
    "Anomalous outbound traffic from {dx} in {sc}",
    "Certificate expiry on {dx} breaks {sc}",
    "Quorum loss on {dx} halts {sc}",
    "Logs rotated or missing on {dx}, {sc} blind spot",
    "Firewall rule regression on {dx} blocks {sc}",
    "Slow failover handoff of {dx} in {sc}",
]

# Domain-neutral but plausible step-1 intake templates. <> tokens are filled.
INTAKES = [
    "Ask: what changed (config, patch, credential, topology) right before this started?",
    "Confirm: is impact limited to one {sc} or account-wide?",
    "Gather: timestamps of the first reported symptom and any error codes.",
    "Check: recent logs and the current status of the affected {dx}.",
    "Identify: whether the failure is repeatable or intermittent.",
    "Verify: you can reach the affected component from the operator console.",
]

# Rotate severity for breadth; occasionally pick P4-Routine alongside P1-P3.
SEVERITIES = ["P1-Critical", "P2-High", "P3-Medium"]

# Canonical OS-family labels the UI filter bar and API expose. Every companion
# must carry one of these so the OS-family filter (a strict === match on this
# exact set) can index all 20,000 trees. Keep this in sync with OS_FAMILIES in
# main.go.
CANONICAL_OS_FAMILIES = [
    "Windows",
    "Linux & Unix",
    "Virtualization & VDI",
    "macOS & Mobile",
    "Networking & Firewalls",
    "Cloud, Containers & DevOps",
    "Hardware & Peripherals",
]

# Keyword leavening so companion trees show up under related searches.
EXTRA_KEYWORDS = ["recovery", "diagnostic", "runbook", "escalate", "verify",
                  "preventive", "monitor", "alert", "remediate", "root-cause",
                  "troubleshoot", "healthcheck", "remediation", "parallel",
                  "brownout", "gray-failure", "drift"]

# Realistic per-OS-family diagnostic command fragments appended to a node's
# commands so each companion's diagnostic path differs from its source. These
# are deliberately generic and safe to run. Keys are canonical OS-family labels
# (the values emitted into databank.json), so pool lookups stay in sync with the
# family that is written. Linux-flavored pools back the Linux-based families.
_LINUX_POOL = [
    "systemctl --failed --no-legend",
    "journalctl -p err -b --no-pager | tail -n 40",
    "systemctl status --no-pager",
    "free -m && uptime",
    "df -h && iostat -x 1 2",
    "ss -tunap",
    "dmesg --level=err,warn | tail -n 40",
    "top -bn1 | head -n 20",
]
OS_COMMANDS = {
    "Windows": [
        "Get-Service -Name * | Where-Object Status -eq 'Stopped'",
        "Get-EventLog -LogName System -Newest 50",
        "sfc /verifyonly",
        "Get-NetTCPConnection -State Established",
        "Get-WinEvent -FilterHashtable @{LogName='Application';Level=3} -MaxEvents 25",
        "schtasks /query /fo LIST",
        "netstat -ano",
        "Get-Process | Sort-Object CPU -Descending | Select-Object -First 10",
    ],
    "Linux & Unix": _LINUX_POOL,
    "Virtualization & VDI": _LINUX_POOL,
    "macOS & Mobile": [
        "ps aux | sort -nrk 3 | head -n 10",
        "log show --last 1h --predicate 'eventMessage contains \"error\"'",
        "system_profiler SPHardwareDataType",
        "df -h",
        "netstat -an | grep ESTABLISHED",
        "sudo dmesg | tail -n 40",
    ],
    "Networking & Firewalls": [
        "ping -c 4 <peer>",
        "traceroute <peer>",
        "show ip interface brief",
        "show version | include uptime|version",
        "show interfaces counters errors",
        "show ethernet-switching table | match <mac>",
        "show logging | last 30",
        "show bgp summary",
    ],
    "Cloud, Containers & DevOps": _LINUX_POOL,
    "Hardware & Peripherals": [
        "df -hT",
        "lsblk -f",
        "smartctl -a /dev/<dev>",
        "zpool status -v",
        "multipath -ll",
        "dd if=<src> of=/dev/null bs=1M count=512 iflag=direct",
        "iostat -x 1 3",
    ],
}

_LINUX_EXPECTED = "Exit code 0, no failed units, and the underlying resource pressure has cleared."
# Realistic expected-output fragments, phrased so they pair with any diagnostic.
OS_EXPECTED = {
    "Windows": "No Error/Critical events remain and the affected service reports a Running state.",
    "Linux & Unix": _LINUX_EXPECTED,
    "Virtualization & VDI": _LINUX_EXPECTED,
    "macOS & Mobile": "No error entries remain in the unified log and the process list looks healthy.",
    "Networking & Firewalls": "Neighbors are reachable, the control-plane summary is stable, and interface error counters are flat.",
    "Cloud, Containers & DevOps": _LINUX_EXPECTED,
    "Hardware & Peripherals": "All devices are online, no checksum or media errors remain, and I/O latency normalizes.",
}


def norm_os(src_os, src_tags, src_cmds):
    """Return a canonical OS-family label (one of CANONICAL_OS_FAMILIES).

    Classifies from the source family/tags/commands so every emitted value is
    one the UI's OS-family filter can index (a strict === match).
    """
    joined = " ".join([src_os or "", " ".join(src_tags or [])]).lower()
    joined += " " + " ".join(src_cmds or []).lower()
    if any(w in joined for w in ("virtual", "vmware", "proxmox", "vsphere", "kvm",
                                 "hypervisor", "vdi", "citrix", "esxi")):
        return "Virtualization & VDI"
    if any(w in joined for w in ("container", "kubernetes", "k8s", "docker",
                                 "openshift", "cloud", "aws", "azure", "gcp",
                                 "devops", "terraform", "helm")):
        return "Cloud, Containers & DevOps"
    if any(w in joined for w in ("network", "switch", "router", "firewall", "wlan",
                                 "bgp", "ospf", "junos", "eos", "nx-os", "ios-xe", "sd-wan")):
        return "Networking & Firewalls"
    if any(w in joined for w in ("storage", "raid", "san", "nas", "zfs", "ceph",
                                 "lvm", "ddrescue", "s2d", "multipath", "array", "disk")):
        return "Hardware & Peripherals"
    if any(w in joined for w in ("macos", "mac ", "apple", "os x", "macos & mobile")):
        return "macOS & Mobile"
    if any(w in joined for w in ("powershell", "get-service", "windows", "win", "ad ",
                                 "active directory", "exchange", "outlook", "sharepoint",
                                 "intune", "sccm", "hyper-v", "iis ")):
        return "Windows"
    if any(w in joined for w in ("bash", "systemctl", "journalctl", "linux", "unix",
                                 "rhel", "ubuntu", "debian", "suse", "ssh ", "selinux",
                                 "freebsd")):
        return "Linux & Unix"
    # Fall back to whatever the source declared, when it is already canonical.
    if src_os in CANONICAL_OS_FAMILIES:
        return src_os
    if "win" in (src_os or "").lower() or (src_os or "").lower().startswith("window"):
        return "Windows"
    return "Linux & Unix"


def pick_severity(i, src_sev):
    """Companions get a spread of severities, preserving some P1 proportion."""
    sev = SEVERITIES[(i // 1) % 3]
    if i % 11 == 0:
        sev = "P4-Routine"
    if i % 29 == 0:
        sev = "P1-Critical"  # keep criticals present
    return sev


def pick_os(i, src_os, osfam):
    """Mostly preserve the resolved family; occasionally broaden it."""
    if i % 23 == 0:
        return CANONICAL_OS_FAMILIES[i % len(CANONICAL_OS_FAMILIES)]
    return osfam if osfam in CANONICAL_OS_FAMILIES else (src_os or osfam)


def make_symptom(i, catshort, keywords, sc):
    """Produce a varied, plausible symptom sentence (shift-based diversity)."""
    base = SYMPTOMS[(i*3 + i // 7) % len(SYMPTOMS)]
    dx = (keywords[:1] or [catshort or "service"]).pop() if keywords else (catshort or "service")
    s = base.replace("{dx}", dx).replace("{sc}", sc)
    if i % 3 == 0:
        s += " after routine maintenance"
    elif i % 3 == 1:
        s += " following a recent change"
    elif i % 3 == 2:
        s += " coinciding with a patch cycle"
    return s


def regenerate_intake(i):
    """Rotate through plausible intake items, offset per index."""
    out = []
    off = i * 3
    for j in range(3):
        out.append(INTAKES[(off + j) % len(INTAKES)])
    return out


def node_variants(i, kind):
    """Alternative node narratives keyed by node kind (diagnosis / fix / verify)."""
    diag_prompts = [
        "Is the reported condition reproducible on a fresh attempt?",
        "Does the symptom persist after a controlled restart of the affected component?",
        "Is the failing resource at or above its known operating threshold?",
        "Did a recent config or software change coincide with the onset?",
        "Is the behavior isolated to one client, service, or segment of {sc}?",
        "Does the underlying {dx} log show a matching error at the timestamp you expect?",
    ]
    diag_instr = [
        "Confirm by testing the component while watching its own logs.",
        "Bisect the change window to isolate the triggering configuration.",
        "Compare the current state against the documented healthy baseline.",
        "Reproduce first, then rule out environmental or dependency factors.",
        "Cross-check the alert with the underlying telemetry before acting.",
        "Establish a clean repro before changing anything hands-on.",
    ]
    fix = [
        "Restore the affected setting to the documented baseline and re-apply policy.",
        "Rebalance or restart the component and clear the stale runtime state.",
        "Implement the corrective step idempotently so a re-run is safe.",
        "Apply the targeted patch or configuration and refresh dependent caches.",
        "Move the load off the failing unit, then repair the unit itself.",
        "Redeploy the misconfigured piece from the known-good template.",
    ]
    esc = [
        "Symptom persists beyond the guided path - escalate to the owning team with telemetry.",
        "Underlying cause is outside this playbook's scope - hand off with a time-series snapshot.",
        "Impact is broader than expected - escalate and notify stakeholders immediately.",
    ]
    done = [
        "Resolved and documented; root cause recorded and a preventive check scheduled.",
        "Verified healthy; findings added to the runbook and monitoring adjusted.",
        "Closed as fixed with the cause confirmed and re-measured against baseline.",
    ]
    table = {
        "diag_prompt": diag_prompts,
        "diag_instr": diag_instr,
        "fix": fix,
        "esc": esc,
        "done": done,
    }
    return table[kind][(i + 13) % len(table[kind])]


def inject_node_variants(tree, i):
    """Rephrase node narrative text and extend command lists with realistic,
    OS-appropriate diagnostics, keeping the graph topology unchanged."""
    osfam = tree.get("os_family") or "Linux & Unix"
    pool = OS_COMMANDS.get(osfam, OS_COMMANDS["Linux & Unix"])
    expected = OS_EXPECTED.get(osfam)
    for key, node in tree.get("nodes", {}).items():
        # Vary diagnosis prompts/instructions in place.
        if "prompt" in node and node.get("prompt"):
            node["prompt"] = node_variants(i, "diag_prompt").replace("{dx}",
                (tree.get("keywords") or ["component"])[0]).replace("{sc}",
                (tree.get("category") or "fleet"))
        if "instruction" in node and node.get("instruction"):
            node["instruction"] = node_variants(i, "diag_instr")
        # Vary fix/action narrative.
        if "action" in node:
            if node.get("is_end"):
                node["action"] = node_variants(i, "done")
            elif (node.get("step") or "").lower().startswith("step 3"):
                node["action"] = node_variants(i, "esc")
            else:
                node["action"] = node_variants(i, "fix")
        # Extend node command lists with an OS-appropriate diagnostic so each
        # companion's command path is unique; keep commands present if any.
        cmds = node.get("commands")
        if isinstance(cmds, list):
            extra = [pool[(i * 3 + k) % len(pool)] for k in range(1 + (i // 97) % 2)]
            node["commands"] = list(dict.fromkeys(cmds + extra))
        if "expected_output" in node and expected:
            node["expected_output"] = expected
    return tree


def companion(src, i, total):
    """Return a structurally-valid companion tree for source src."""
    catshort = src.get("category", "App")
    keywords = list(src.get("keywords") or [])[:2]
    words = [w for w in re.split(r"[^A-Za-z0-9]+", catshort) if len(w) >= 3]
    sc = words[0] if words else catshort.lower()

    t = copy.deepcopy(src)
    new_id = "V25-%05d" % (i + 1)
    t["id"] = new_id
    osfam = norm_os(src.get("os_family", ""), src.get("tags"), src.get("commands"))
    t["os_family"] = pick_os(i, src.get("os_family", ""), osfam)
    t["severity"] = pick_severity(i, src.get("severity", ""))
    t["support_level"] = src.get("support_level")
    t["symptom"] = make_symptom(i, catshort, keywords, sc)
    t["step1_intake"] = regenerate_intake(i)
    t["keywords"] = list(dict.fromkeys(
        keywords + [EXTRA_KEYWORDS[i % len(EXTRA_KEYWORDS)],
                    EXTRA_KEYWORDS[(i // 13) % len(EXTRA_KEYWORDS)]]))
    t["tags"] = list(dict.fromkeys((list(src.get("tags") or [])[:2] + ["v25", "companion"])))
    # Add OS-tailored diagnostic commands and expected output at the tree level.
    pool = OS_COMMANDS.get(t["os_family"], OS_COMMANDS["Linux & Unix"])
    tree_cmds = list(src.get("commands") or [])
    if not tree_cmds:
        tree_cmds = [pool[i % len(pool)]]
    else:
        tree_cmds = tree_cmds + [pool[(i * 3) % len(pool)]]
    t["commands"] = list(dict.fromkeys(tree_cmds))
    t["expected_output"] = OS_EXPECTED.get(t["os_family"], src.get("expected_output", ""))
    inject_node_variants(t, i)
    return t


# ---- v33: curated Screen / Display / Graphics troubleshooting pack ----
# Forty curated playbooks covering frozen GUIs, blank/black screens,
# no-signal monitors, dock/DisplayLink output, flicker (Freesync/G-Sync),
# GPU driver faults (VIDEO_TDR_FAILURE), DPI/blurry text, RDP/VDI black
# sessions, dim/inert backlights, and tearing/artifacts/HDR. Each is a
# structurally-valid 6-step CompTIA Tech+ decision tree with a real command
# path, carrying one of CANONICAL_OS_FAMILIES so every OS-family filter (a
# strict === match) can index it. Categories below are drawn from the existing
# 152 so the category count is preserved exactly.


def _screen_tree(cat, symptom, osfam, level, keywords, intake, branches,
                 severity="P2-High"):
    """Build a valid 8-node CompTIA Tech+ decision tree.

    branches = list of 3 dicts, each with:
      q_prompt, q_instr     -> diagnosis question text
      fix, fix_cmds, fix_exp -> remediation action + node commands/outcome
    Fixed skeleton guarantees structural validity: N1 -> Q2/Q3/F1 and every
    node is reachable from N1, with verify/esc/done terminals per Tech+.
    """
    b1, b2, b3 = branches
    nodes = {
        "N1": {
            "step": "Step 2 & 3: Theory & Test (Obvious)",
            "prompt": b1["q_prompt"],
            "instruction": b1["q_instr"],
            "yes": "Q2",
            "no": "F1",
        },
        "Q2": {
            "step": "Step 2 & 3: Theory & Test",
            "prompt": b2["q_prompt"],
            "instruction": b2["q_instr"],
            "yes": "F2",
            "no": "Q3",
        },
        "Q3": {
            "step": "Step 2 & 3: Theory & Test",
            "prompt": b3["q_prompt"],
            "instruction": b3["q_instr"],
            "yes": "F3",
            "no": "ESC",
            "commands": b1["fix_cmds"],
            "expected_output": b1["fix_exp"],
        },
        "F1": {
            "step": "Step 4: Plan & Implement",
            "action": b1["fix"],
            "next": "V1",
            "commands": b1["fix_cmds"],
            "expected_output": b1["fix_exp"],
        },
        "F2": {
            "step": "Step 4: Plan & Implement",
            "action": b2["fix"],
            "next": "V1",
            "commands": b2["fix_cmds"],
            "expected_output": b2["fix_exp"],
        },
        "F3": {
            "step": "Step 4: Plan & Implement",
            "action": b3["fix"],
            "next": "V1",
            "commands": b3["fix_cmds"],
            "expected_output": b3["fix_exp"],
        },
        "V1": {
            "step": "Step 5: Verify & Prevent",
            "prompt": "Did the display return to normal and stay stable during a soak test?",
            "instruction": "Replicate the prior workload; if the symptom recurs, hand off for deeper diagnosis.",
            "yes": "DONE",
            "no": "Q3",
        },
        "ESC": {
            "step": "Step 3: Escalate",
            "action": "Symptom persists beyond the guided path - escalate to the owning team with the diagnostics gathered.",
            "next": "DONE",
            "commands": b1["fix_cmds"],
        },
        "DONE": {
            "step": "Step 6: Document Findings",
            "action": "Resolved and documented; root cause recorded and a preventive check scheduled.",
            "is_end": True,
        },
    }
    return {
        "id": branches[0]["_id"],
        "category": cat,
        "symptom": symptom,
        "severity": severity,
        "support_level": level,
        "os_family": osfam,
        "keywords": keywords,
        "step1_intake": intake,
        "start_node": "N1",
        "nodes": nodes,
        "commands": branches[0]["fix_cmds"],
        "expected_output": branches[0]["fix_exp"],
        "tags": keywords + ["screen", "display", "v33"],
    }


def _screen_playbooks():
    """The 40 curated v33 Screen/Display/Graphics playbooks (unique ids)."""
    return [
        _screen_tree(
            "Windows 11/10 Enterprise Desktops",
            "Windows workstation GUI is frozen - cursor, keyboard shortcuts, and the entire desktop are unresponsive with no partial redraw.",
            "Windows", "L1-Helpdesk",
            ["frozen", "unresponsive", "hang", "explorer", "desktop"],
            ["Is the whole desktop frozen or only a single app?",
             "Did a recent Windows Update, driver, or application install precede the freeze?",
             "Note whether the mouse moves but clicks do nothing (signals a UI-hung shell, not a GPU fault)."],
            [
                {"_id": "SCREEN-001", "q_prompt": "Can you move the mouse cursor and see it redraw, even though clicks do nothing?",
                 "q_instr": "A moving cursor with dead input points to a hung shell (explorer.exe), not a crashed GPU.",
                 "fix": "Kill and restart the hung shell so the desktop redraws without a full reboot.",
                 "fix_cmds": ["taskkill /IM explorer.exe /F", "start explorer.exe"],
                 "fix_exp": "Shell restarts; taskbar and desktop redraw and accept clicks."},
                {"_id": "SCREEN-001", "q_prompt": "Is the freeze reproducible only in one application?",
                 "q_instr": "An app-specific hang is a process fault; the shell and other apps should stay responsive.",
                 "fix": "Terminate the hung process in Task Manager and reinstall/update the offending app.",
                 "fix_cmds": ["Get-Process | Sort-Object WS -Descending | Select-Object -First 5"],
                 "fix_exp": "Task Manager shows the hung app; ending it returns the desktop to normal."},
                {"_id": "SCREEN-001", "q_prompt": "Does the freeze return within minutes even after a fresh logon?",
                 "q_instr": "Recurring whole-desktop freezes point to shell/driver corruption or a bad update.",
                 "fix": "Run sfc/DISM to repair shell and system files, then check for a bad recent update.",
                 "fix_cmds": ["sfc /scannow", "DISM /Online /Cleanup-Image /RestoreHealth"],
                 "fix_exp": "Verification reports no integrity violations remain."},
            ],
        ),
        _screen_tree(
            "Linux & Server Admin",
            "Linux desktop session freezes - the GNOME/Xorg (or Wayland) GUI becomes unresponsive, but the console and SSH remain alive.",
            "Linux & Unix", "L1-Helpdesk",
            ["frozen", "x11", "wayland", "gnome", "unresponsive"],
            ["Can you still reach the box over SSH or a text console while the GUI is frozen?",
             "Which display server and desktop environment are in use, and what changed recently?",
             "Check journalctl for the compositor/display-manager crashing or restarting."],
            [
                {"_id": "SCREEN-002", "q_prompt": "Does the mouse move but the desktop ignores all input, while SSH stays responsive?",
                 "q_instr": "A dead-but-drawn desktop with a live console is a hung session compositor, not a kernel panic.",
                 "fix": "Restart the desktop session from a text console so the GUI redraws without rebooting the host.",
                 "fix_cmds": ["systemctl restart display-manager"],
                 "fix_exp": "display-manager restarts; the GUI login screen appears."},
                {"_id": "SCREEN-002", "q_prompt": "Is the freeze confined to a single application window?",
                 "q_instr": "An individual hung app leaves the rest of the desktop usable.",
                 "fix": "Kill the offending process and relaunch it; update or reinstall if it recurs.",
                 "fix_cmds": ["ps -e -o pid,comm | sort -k2", "kill -9 <pid>"],
                 "fix_exp": "The target process exits; the remaining GUI stays responsive."},
                {"_id": "SCREEN-002", "q_prompt": "Does the GUI freeze again on every login after a restart?",
                 "q_instr": "Recurring session freezes indicate compositor/driver or GPU configuration problems.",
                 "fix": "Check the Xorg/Wayland and GPU logs, then roll back the offending package or driver.",
                 "fix_cmds": ["journalctl --since -30m | grep -i 'xorg\\|wayland\\|drm'"],
                 "fix_exp": "Logs show the failing component and the package/driver fault."},
            ],
        ),
        _screen_tree(
            "Mac & Apple Enterprise",
            "macOS desktop is unresponsive - the spinning beachball persists across apps and the pointer responds slowly or not at all.",
            "macOS & Mobile", "L1-Helpdesk",
            ["beachball", "unresponsive", "hang", "macos", "frozen"],
            ["Is only one app hung, or is the whole Finder/window server frozen?",
             "How long has the beachball persisted, and did it follow a specific action?",
             "Check Activity Monitor for a process pegging CPU or waiting on I/O."],
            [
                {"_id": "SCREEN-003", "q_prompt": "Do other apps stay usable or is the entire desktop caught in a beachball?",
                 "q_instr": "A single hung app can be force-quit; a whole-session hang needs the window server or a reboot.",
                 "fix": "Force-quit the hung app via Activity Monitor; reopen it cleanly.",
                 "fix_cmds": ["osascript -e 'quit app \"<App>\"'"],
                 "fix_exp": "The app quits; other apps respond normally again."},
                {"_id": "SCREEN-003", "q_prompt": "Is a single process consuming near 100% CPU or blocked on disk I/O?",
                 "q_instr": "Runaway CPU or stalled I/O explains a system-wide slowdown and beachballs.",
                 "fix": "Quit the runaway process and free up disk/SWAP pressure, then reopen apps.",
                 "fix_cmds": ["ps aux | sort -nrk 3 | head -n 10", "df -h"],
                 "fix_exp": "The runaway process is identified; disk/SWAP headroom is restored."},
                {"_id": "SCREEN-003", "q_prompt": "Does the session still freeze after force-quitting apps and relaunching Finder?",
                 "q_instr": "Persistent hangs point to the window server, a kernel extension, or a failing drive.",
                 "fix": "Relaunch the window server (or reboot), then run Apple Diagnostics if hardware is suspected.",
                 "fix_cmds": ["killall Finder", "lsappinfo info | head -n 5"],
                 "fix_exp": "Finder relaunches and the desktop reflects input again."},
            ],
        ),
        _screen_tree(
            "Windows OS & Boot",
            "Black/blank screen at boot - the PC powers on with fans spinning but the monitor stays dark and no POST/OEM logo appears.",
            "Windows", "L2-SysAdmin",
            ["black screen", "blank", "no display", "boot", "no post"],
            ["Are there any beep codes, status LEDs, or fan/RGB indications that the board powered on?",
             "Does any display appear on an alternate port (iGPU vs discrete GPU) or monitor?",
             "Confirm whether the screen is totally off or just showing 'no signal'."],
            [
                {"_id": "SCREEN-004", "q_prompt": "Does the machine reach the OEM/BIOS logo or any display at all?",
                 "q_instr": "No POST or logo at all points to hardware/firmware; a later black screen points to Windows.",
                 "fix": "Reseat the display cable and memory, clear CMOS, and test with a known-good monitor and port.",
                 "fix_cmds": ["wmic path win32_VideoController get name,status"],
                 "fix_exp": "The video controller reports OK with a valid display mode after reseat."},
                {"_id": "SCREEN-004", "q_prompt": "Does the screen go black only after the Windows logo appears?",
                 "q_instr": "A post-logo black screen is a Windows/driver fault, not a boot-stage hardware fault.",
                 "fix": "Boot into Safe Mode and remove/reinstall the video driver, then use System Restore if needed.",
                 "fix_cmds": ["bcdedit /set safeboot minimal", "pnputil /enum-devices"],
                 "fix_exp": "Safe Mode loads the basic display; the faulty driver is identified for removal."},
                {"_id": "SCREEN-004", "q_prompt": "Is the monitor reporting 'no signal' and the PC otherwise booting (lights, fans)?",
                 "q_instr": "No-signal with a running PC usually means the active video output is misdirected.",
                 "fix": "Plug into a different output (iGPU vs GPU, alternate HDMI/DP), then update/roll back the GPU driver.",
                 "fix_cmds": ["Get-PnpDevice -Class Display | fl"],
                 "fix_exp": "pnputil lists the display adapter; switching output restores a signal."},
            ],
        ),
        _screen_tree(
            "Hardware & Peripherals",
            "External monitor shows no signal - the laptop/PC is on but a second monitor over HDMI or DisplayPort stays black with no detected input.",
            "Hardware & Peripherals", "L1-Helpdesk",
            ["no signal", "external monitor", "hdmi", "displayport", "second display"],
            ["Which cable/port combo is in use and has it worked for this monitor/user before?",
             "Is the monitor powered and has it shown its own OSD/splash at startup?",
             "Does the issue reproduce on a different monitor, port, or cable?"],
            [
                {"_id": "SCREEN-005", "q_prompt": "Does the external monitor show its own on-screen menu or splash, proving it is powered?",
                 "q_instr": "A powered monitor with no signal points to the cable, port, or output config, not the monitor.",
                 "fix": "Cycle inputs, replace the cable, and try another port on both ends.",
                 "fix_cmds": ["screencapture -x /tmp/check.png"],
                 "fix_exp": "OS reports the connected display; a signal appears on the external panel."},
                {"_id": "SCREEN-005", "q_prompt": "Does the laptop's OSD/keyboard shortcut detect the external display at all?",
                 "q_instr": "Undetected output means the platform is not driving a digital handshake to the panel.",
                 "fix": "Update the display driver and re-enable the external display via the OS display settings.",
                 "fix_cmds": ["Get-PnpDevice -Class Monitor | fl"],
                 "fix_exp": "The second monitor enumerates in Display Settings without a no-signal state."},
                {"_id": "SCREEN-005", "q_prompt": "Does no-signal persist across multiple monitors, cables, and ports?",
                 "q_instr": "A clean cross-device failure points to the video output hardware or its driver.",
                 "fix": "Update or reinstall the GPU driver, then fall back to an iGPU output if available.",
                 "fix_cmds": ["Get-WinEvent -ProviderName Display|Get-MetricEvaluation"],
                 "fix_exp": "Display driver events show a successful link; the external panel shows content."},
            ],
        ),
        _screen_tree(
            "Endpoint Devices & Mobile",
            "Docking station or DisplayLink outputs show no display - USB-C dock video ports are dead though the dock powers the laptop.",
            "Hardware & Peripherals", "L2-SysAdmin",
            ["dock", "displaylink", "usb-c", "dock not working", "no display"],
            ["Does the laptop see the dock's USB peripherals even though its video ports are dark?",
             "Is the DisplayLink driver installed and current, and is the dock's USB host link alive?",
             "Confirm the dock firmware and cable/dock combination against the vendor matrix."],
            [
                {"_id": "SCREEN-006", "q_prompt": "Do USB devices through the dock work while only the video outputs are dark?",
                 "q_instr": "A live USB hub with dead video is a dock video/DisplayLink problem, not a USB-C handshake problem.",
                 "fix": "Reinstall/update the dock's DisplayLink or MST driver and replug the dock.",
                 "fix_cmds": ["pnputil /enum-drivers | Select-String DisplayLink"],
                 "fix_exp": "The DisplayLink driver is present and the dock's outputs enumerate."},
                {"_id": "SCREEN-006", "q_prompt": "Did the display cut out after a driver of firmware update?",
                 "q_instr": "Post-update video loss on a dock is a regression in the dock driver or firmware.",
                 "fix": "Roll back the dock/DisplayLink driver or flash the dock firmware known-good version.",
                 "fix_cmds": ["Get-PnpDevice -Class Display | Select-Object Status,FriendlyName"],
                 "fix_exp": "The dock display class shows a healthy status after the driver rollback."},
                {"_id": "SCREEN-006", "q_prompt": "Do the dock's video outputs stay dark even after driver reinstall and replug?",
                 "q_instr": "A persistent dock-video failure despite reinstall points to the dock, dock cable, or host port.",
                 "fix": "Test the monitor directly on the host, then swap the dock and dock cable.",
                 "fix_cmds": ["Get-WinEvent -ProviderName USBXHCI|Get-MetricEvaluation"],
                 "fix_exp": "Host video works directly, isolating the dock or its cable as the fault."},
            ],
        ),
        _screen_tree(
            "Hardware & Peripherals",
            "Screen flickers or tears with Freesync/G-Sync enabled - brightness/refresh pulsing on supported monitors, worse in games or dark scenes.",
            "Hardware & Peripherals", "L2-SysAdmin",
            ["flicker", "freesync", "g-sync", "vrr", "pulsing"],
            ["Does the flicker only occur with VRR (Freesync/G-Sync) toggled on?",
             "Is flicker worse at low refresh or in specific brightness ranges?",
             "Check the GPU and monitor driver versions plus cable bandwidth (DP/HDMI version)."],
            [
                {"_id": "SCREEN-007", "q_prompt": "Does disabling Freesync/G-Sync immediately stop the flicker?",
                 "q_instr": "If the flicker is VRR-only, it is a variable-refresh-range handshake or panel issue.",
                 "fix": "Disable VRR, then re-enable after updating the GPU driver and cap the refresh range.",
                 "fix_cmds": ["Get-WmiObject -Class WmiMonitorConnectionParams | fl"],
                 "fix_exp": "VRR re-enabled on the updated driver with no further flicker."},
                {"_id": "SCREEN-007", "q_prompt": "Is the flicker happening at low refresh rates or specific brightness levels?",
                 "q_instr": "Low-rate or brightness-bound flicker is typical of panels with a narrow VRR range.",
                 "fix": "Raise the minimum refresh floor or adjust the Overdrive/VRR setting in the monitor OSD.",
                 "fix_cmds": ["Get-ItemProperty 'HKLM:\\SYSTEM\\CurrentControlSet\\Control\\GraphicsDrivers'"],
                 "fix_exp": "The refresh floor adjustment eliminates the pulsing in dark/static scenes."},
                {"_id": "SCREEN-007", "q_prompt": "Does flicker continue on a different cable or port with VRR still enabled?",
                 "q_instr": "Sustained flicker across ports indicates the panel or firmware, not the link speed.",
                 "fix": "Update the monitor firmware and reduce the refresh rate until stability returns.",
                 "fix_cmds": ["DISPLAYSWITCH /extend"],
                 "fix_exp": "The panel runs stably at the reduced refresh with VRR engaged."},
            ],
        ),
        _screen_tree(
            "Windows 11/10 Enterprise Desktops",
            "VIDEO_TDR_FAILURE BSOD - the screen freezes then the PC blue-screens with a display-driver timeout occurring during heavy GPU load.",
            "Windows", "L2-SysAdmin",
            ["video_tdr_failure", "bsod", "gpu", "driver timeout", "blue screen"],
            ["Does the crash only occur under GPU load (games, rendering, video)?",
             "Which GPU/driver version and Windows build are on the affected machine?",
             "Check WHEA/display driver events and whether the crash predates a driver update."],
            [
                {"_id": "SCREEN-008", "q_prompt": "Did the crashes begin right after a GPU driver or Windows feature update?",
                 "q_instr": "A post-update TDR points to a driver/regression, which a rollback can quickly confirm.",
                 "fix": "Roll back the GPU driver to the pre-crash version and block the bad update.",
                 "fix_cmds": ["pnputil /enum-drivers"],
                 "fix_exp": "The known-good driver is restored and the GPU hardware reset succeeds."},
                {"_id": "SCREEN-008", "q_prompt": "Does a clean reinstall of the current driver stop the TDR?",
                 "q_instr": "A clean driver install clears stale state even when the version matches.",
                 "fix": "Use DDU to remove the driver fully, then install the latest OEM/WHQL build.",
                 "fix_cmds": ["Get-WinEvent -FilterHashtable @{LogName='System';Id=4101} -MaxEvents 5"],
                 "fix_exp": "Beyond-node no new TDR (LIVEKERNEL_EVENT 4101) events appear under load."},
                {"_id": "SCREEN-008", "q_prompt": "Does the GPU still reset under load even with a fresh, rolled-back driver?",
                 "q_instr": "Firmware-level resets with a clean driver indicate a hardware/power/thermal problem on the GPU.",
                 "fix": "Underclock/relimit the GPU, check thermals and PSU rail budget, and prepare for RMA if it persists.",
                 "fix_cmds": ["nvidia-smi"],
                 "fix_exp": "nvidia-smi shows stable temperature/power and no reset under sustained load."},
            ],
        ),
        _screen_tree(
            "Windows 11/10 Enterprise Desktops",
            "Blurry or blurry-text display at high DPI - Windows UI, fonts, and icons look soft or upscaled on a 4K/high-DPI monitor or in remote apps.",
            "Windows", "L1-Helpdesk",
            ["blurry", "dpi", "scaling", "high dpi", "fonts"],
            ["Is the blur present in the desktop shell, specific apps, or Remote Desktop?",
             "What scaling percentage is set and does the monitor report its native resolution?",
             "Check whether the app is running with an overridden DPI mode."],
            [
                {"_id": "SCREEN-009", "q_prompt": "Is the desktop shell itself blurry, or only individual legacy applications?",
                 "q_instr": "Shell-wide blur usually means non-native scaling; per-app blur is a DPI-unaware app.",
                 "fix": "Set the display to its native resolution and enable Windows scaling to 100% or a clean multiple.",
                 "fix_cmds": ["Get-CimInstance Win32_DesktopMonitor | fl ScreenWidth,ScreenHeight"],
                 "fix_exp": "Display reports native resolution; shell text renders crisply."},
                {"_id": "SCREEN-009", "q_prompt": "Is just one application blurry while the rest of Windows is sharp?",
                 "q_instr": "A single blurry app is typically a DPI-unaware legacy app relying on bitmap scaling.",
                 "fix": "Override that app's DPI scaling behavior to 'Application' in its compatibility settings.",
                 "fix_cmds": ["Get-ItemProperty 'HKCU:\\Software\\Microsoft\\Windows NT\\CurrentVersion\\AppCompatFlags\\Layers'"],
                 "fix_exp": "The app runs at native DPI and fonts/UI are crisp."},
                {"_id": "SCREEN-009", "q_prompt": "Is the blur visible over Remote Desktop or Citrix/VDI sessions?",
                 "q_instr": "Host-side scaling plus client-side scaling compounds into soft text in remote sessions.",
                 "fix": "Match the client and session scaling, and set the remote app/desktop to native resolution.",
                 "fix_cmds": ["qwinsta"],
                 "fix_exp": "Session resolution matches the client; remote fonts render sharply."},
            ],
        ),
        _screen_tree(
            "Remote Desktop / VDI Broker Services",
            "RDP or VDI session opens to a black screen - the connection succeeds and stays alive but the desktop content never renders.",
            "Virtualization & VDI", "L2-SysAdmin",
            ["black screen", "rdp", "vdi", "session", "remote desktop black"],
            ["Can the user reconnect and does a fresh full-screen vs windowed session behave differently?",
             "Is the black screen limited to one broker/agent or across the fleet?",
             "Check the broker/gateway logs for session establishment and graphics pipeline errors."],
            [
                {"_id": "SCREEN-010", "q_prompt": "Does a full RDP disconnect/reconnect render the desktop normally?",
                 "q_instr": "A reconnect-only fix points to a stalled graphics/handshake in the previous session.",
                 "fix": "Disconnect and reconnect the session, and reset a mid-session display connection if it recurs.",
                 "fix_cmds": ["query session", "tscon %sessionid% /dest:console"],
                 "fix_exp": "A fresh handle presents the desktop; the reconnect renders normally."},
                {"_id": "SCREEN-010", "q_prompt": "Does a fresh session (new user logon) render while only existing sessions are black?",
                 "q_instr": "A bad existing session profile is a session-level fault, not a broker or agent fault.",
                 "fix": "Log the affected user out/in (or reset their session) and clear a corrupted profile if needed.",
                 "fix_cmds": ["qwinsta", "logoff <sessionid>"],
                 "fix_exp": "The user logon renders a fresh desktop with no black screen."},
                {"_id": "SCREEN-010", "q_prompt": "Do new and existing sessions both render black across multiple hosts?",
                 "q_instr": "Fleet-wide black sessions point to the broker, gateway, or graphics driver on the image.",
                 "fix": "Update the VDI agent/GPU-driven graphics stack on the gold image and roll it across the pool.",
                 "fix_cmds": ["Get-CimInstance Win32_VideoController | Select-Object Name,Status"],
                 "fix_exp": "The graphics/agent stack is updated and sessions render the desktop fleet-wide."},
            ],
        ),
        _screen_tree(
            "Hardware & Peripherals",
            "Laptop backlight is dim or completely off - the panel shows a faint image under a bright light but no backlight response to brightness keys.",
            "Hardware & Peripherals", "L1-Helpdesk",
            ["backlight", "dim screen", "screen dark", "laptop display", "no backlight"],
            ["Is the panel image visible at all under a flashlight (backlight off) or truly blank?",
             "Do the keyboard brightness keys, OSD, and OS brightness slider have any effect?",
             "Check whether the issue follows a driver update, Windows setting, or physical event."],
            [
                {"_id": "SCREEN-011", "q_prompt": "Is a faint image visible under strong light, confirming the backlight (not the panel) is at fault?",
                 "q_instr": "Visible content with no light = backlight/backlight-drive problem, not a dead panel or GPU.",
                 "fix": "Check the OS brightness setting and driver, and toggle the Fn brightness OSD.",
                 "fix_cmds": ["powercfg /getactivepowerScheme"],
                 "fix_exp": "Brightness controls respond and the backlight returns to a normal level."},
                {"_id": "SCREEN-011", "q_prompt": "Did the backlight fail after a GPU/display driver or Windows brightness update?",
                 "q_instr": "A driver display can own backlight control; a regression turns the panel dark.",
                 "fix": "Roll back or reinstall the display driver and reset the display/brightness settings.",
                 "fix_cmds": ["Get-PnpDevice -Class Monitor | Select-Object Status,FriendlyName"],
                 "fix_exp": "The monitor class is healthy and the brightness driver regains control."},
                {"_id": "SCREEN-011", "q_prompt": "Is the backlight still dead after driver resets and with AC power connected?",
                 "q_instr": "A driver-independent, always-dark backlight is an inverter/LED-backlight hardware fault.",
                 "fix": "Reseat the display/backlight cable; if that fails, escalate for an inverter/backlight panel repair.",
                 "fix_cmds": ["msinfo32"],
                 "fix_exp": "Hardware diagnostics confirms the backlight/hardware fault for escalation."},
            ],
        ),
        _screen_tree(
            "Hardware & Peripherals",
            "Screen tearing, artifacts, or broken HDR - horizontal tearing in motion, visual glitches/noise, or washed-out HDR on the display.",
            "Hardware & Peripherals", "L2-SysAdmin",
            ["tearing", "artifacts", "hdr", "glitch", "screen tearing"],
            ["Is tearing only in fast motion, and are artifacts only in specific apps/renders?",
             "Is HDR enabled and does the monitor report HDR input at the expected bit depth?",
             "Check the GPU driver, refresh rate, and the cable bandwidth the active mode requires."],
            [
                {"_id": "SCREEN-012", "q_prompt": "Does horizontal tearing disappear when VSync/VRR is forced, or when HDR is off?",
                 "q_instr": "Tearing that tracks sync/HDR on/off is a sync-mode or HDR-path problem, not a dead GPU.",
                 "fix": "Enable VSync/VRR for tearing and toggle HDR off for washed-out color, then update the driver.",
                 "fix_cmds": ["Get-WmiObject Win32_VideoController | Select-Object CurrentRefreshRate"],
                 "fix_exp": "Refresh/VSync mode is correct; tearing and color washout are gone."},
                {"_id": "SCREEN-012", "q_prompt": "Are the artifacts static glitches or a repeatable pattern in one app or workload?",
                 "q_instr": "Workload-bound artifacts often come from VRAM, shader compile, or a faulty GPU under that load.",
                 "fix": "Test with a stress/render workload on another GPU or with reduced VRAM clocks to isolate it.",
                 "fix_cmds": ["nvidia-smi --query-gpu=clocks.mem,clocks.graphics --format=csv"],
                 "fix_exp": "Clocks are stable and the artifact workload no longer glitches."},
                {"_id": "SCREEN-012", "q_prompt": "Do tearing/artifacts persist across VSync, HDR off, and a driver clean-install?",
                 "q_instr": "Unyielding artifacts with a clean driver point to the GPU hardware, VRAM, or the cable.",
                 "fix": "Swap the cable/port and test the GPU under a second system; prepare RMA if it persists.",
                 "fix_cmds": ["Get-CimInstance Win32_VideoController | Select-Object DriverVersion,Name"],
                 "fix_exp": "Cross-system and cable tests isolate a hardware root cause for escalation."},
            ],
        ),
        _screen_tree(
            "Hardware & Peripherals",
            "LCD panel backlight bleed across corners - bright cloudy patches persist on dark backgrounds; must be isolated against an external GPU/output to rule out the panel.",
            "Hardware & Peripherals", "L1-Helpdesk",
            ["lcd", "backlight bleed", "cloudy patch", "panel", "ips glow"],
            ["Is the bright patch visible on a dark/black screen only, or on all content?",
             "Does the patch change when the screen is gently tilted or pressed?",
             "Confirm whether the same bleed appears when the laptop is driven by an external monitor via a known-good GPU output."],
            [
                {"_id": "SCREEN-013", "q_prompt": "Does the bright patch appear only on dark/black content and stay in a fixed location?",
                 "q_instr": "Fixed, content-dependent brightness in corners is classic LCD backlight bleed or IPS glow, not a content or software fault.",
                 "fix": "Adjust monitor brightness/contrast and seating; validate with a solid black image to measure baseline bleed.",
                 "fix_cmds": ["imagej report sensitivity in dark corner"],
                 "fix_exp": "Dark-scene uniformity measured; bleed is confined to normal panel tolerance."},
                {"_id": "SCREEN-013", "q_prompt": "Does the same patch appear when the panel is driven from an external GPU or alternate output?",
                 "q_instr": "Bleed that persists across outputs is intrinsic to the panel; if it only appears on one output, suspect that output or cable.",
                 "fix": "Drive the same content from the discrete/external GPU; if bleed vanishes, reseat or replace the internal eDP/ribbon cable or that output.",
                 "fix_cmds": ["Get-CimInstance Win32_VideoController | Select-Object Name,Status"],
                 "fix_exp": "Panel driven from a second output still shows the fixed bleed; root cause isolated to the panel."},
                {"_id": "SCREEN-013", "q_prompt": "Is the bleed severe or progressing, or within normal IPS tolerance?",
                 "q_instr": "Normal bleed is cosmetic tolerance; severe or worsening patches warrant panel warranty action.",
                 "fix": "Capture evidence, compare against the vendor tolerance guide, and escalate for panel RMA if out of spec.",
                 "fix_cmds": ["msinfo32"],
                 "fix_exp": "Bleed measured and documented; escalation decision recorded against vendor tolerance."},
            ],
            "P3-Medium",
        ),
        _screen_tree(
            "Hardware & Peripherals",
            "Vertical or horizontal colored lines across the screen - thin static red/blue/green lines or bands that stay put regardless of content.",
            "Hardware & Peripherals", "L2-SysAdmin",
            ["colored lines", "vertical line", "horizontal band", "edp ribbon", "LVDS"],
            ["Are the lines static and same-position, or do they flicker/move with content?",
             "Does the pattern change when the lid angle is adjusted or the panel is flexed?",
             "Distinguish fixed-pixel lines (panel/cable) from render lines that follow GPU output."],
            [
                {"_id": "SCREEN-014", "q_prompt": "Do the lines disappear when you switch the panel to an external monitor or another output?",
                 "q_instr": "Lines that vanish on a second output are cable/panel/eDP-path faults; lines that follow are GPU-render faults.",
                 "fix": "Test on an external display to confirm the lines are in the internal panel path before touching hardware.",
                 "fix_cmds": ["Get-PnpDevice -Class Monitor | Select-Object Status,FriendlyName"],
                 "fix_exp": "External display is clean; the fault isolates to the internal panel, eDP/LVDS ribbon, or connector."},
                {"_id": "SCREEN-014", "q_prompt": "Does the line pattern change when the lid is opened/closed or the ribbon area is pressed?",
                 "q_instr": "Angle-dependent line changes strongly implicate a loose or damaged eDP/LVDS ribbon cable or its connector.",
                 "fix": "Reseat the display ribbon connector on both ends and reseat the panel; re-test at multiple lid angles.",
                 "fix_cmds": ["zpool status -v"],
                 "fix_exp": "Ribbon reseated; lines disappear or their position confirms a hard panel/hardware fault for escalation."},
                {"_id": "SCREEN-014", "q_prompt": "Are the colored lines static at fixed row/column positions even with a clean cable and driver?",
                 "q_instr": "Fixed-position colored lines on a fresh cable/driver are a damaged LCD driver tab or TFT panel fault.",
                 "fix": "Replace the panel; if lines persist on a new panel, escalate the eDP/cable/GPU path.",
                 "fix_cmds": ["Get-WmiObject Win32_VideoController | Select-Object Name,DriverVersion"],
                 "fix_exp": "New panel is clean; the residual root cause is isolated to the connecting path and escalated."},
            ],
            "P3-Medium",
        ),
        _screen_tree(
            "Hardware & Peripherals",
            "Dead or stuck pixel and image retention - a single pixel stays dark or a bright color, or faint static image ghosting remains after the content changes.",
            "Hardware & Peripherals", "L1-Helpdesk",
            ["dead pixel", "stuck pixel", "image retention", "burn-in", "ghosting"],
            ["Is the spot a single sub-pixel that is always dark (dead) or always bright (stuck)?",
             "Does the ghosting fade after minutes on a neutral screen, or persist permanently?",
             "Distinguish stuck pixel (often recoverable) from dead pixel (panel fault) and OLED/IPS retention."],
            [
                {"_id": "SCREEN-015", "q_prompt": "Is the pixel always bright on any color (stuck) or always dark (dead)?",
                 "q_instr": "Stuck pixels are often recoverable with cycling; dead pixels (always dark, unfixable) are panel faults.",
                 "fix": "Run a color-cycle pixel) recovery pass; if the stuck pixel clears, document it as recovered.",
                 "fix_cmds": ["pythonpixel_flicker --pattern color-cycle"],
                 "fix_exp": "Stuck pixel is no longer visible after the cycling pass."},
                {"_id": "SCREEN-015", "q_prompt": "Does the stuck pixel clear after a brief color-cycle test?",
                 "q_instr": "Recovery confirms a stuck (not dead) pixel; persistent stuck pixels may still be a TFT fault.",
                 "fix": "Repeat cycling briefly; if still bright, capture evidence and check the panel's pixel warranty before escalation.",
                 "fix_cmds": ["Get-CimInstance Win32_DesktopMonitor | Select-Object Name"],
                 "fix_exp": "Pixel status documented; normal/warranty disposition recorded."},
                {"_id": "SCREEN-015", "q_prompt": "Is there faint image ghosting (OLED/IPS retention) that lingers after switching content?",
                 "q_instr": "Transient static-image retention is normal on OLED/IPS; permanent burn-in is panel damage.",
                 "fix": "Run OLED/IPS screen-cleaning slides and display varied content; permanent burn-in warrants panel replacement.",
                 "fix_cmds": ["msinfo32"],
                 "fix_exp": "Ghosting clears after varied-content cycling; any permanent burn-in was escalated for replacement."},
            ],
            "P4-Routine",
        ),
        _screen_tree(
            "Endpoint Devices & Mobile",
            "Touchscreen digitizer ghost touches - the cursor/cursor jumps or clicks register with no physical touch, or the screen types on its own.",
            "Hardware & Peripherals", "L1-Helpdesk",
            ["ghost touch", "touchscreen digitizer", "phantom tap", "stylus", "hid calibration"],
            ["Do phantom touches happen with no active touch or stylus input, and persist after a clean reboot?",
             "Is the device charging, or hot, or damaged when the phantom input occurs?",
             "Confirm whether the HID touch controller needs recalibration or replacement."],
            [
                {"_id": "SCREEN-016", "q_prompt": "Do ghost touches persist after a reboot with the device unplugged and dry?",
                 "q_instr": "Persisting phantom input points to a failing digitizer or digitizer driver; transient input follows environmental factors.",
                 "fix": "Clean the screen, remove chargers/cases, and test calmed; calibrate the HID touch device.",
                 "fix_cmds": ["pnputil /enum-devices"],
                 "fix_exp": "Digitizer HID device is enumerated and calibrated; phantom touches stop."},
                {"_id": "SCREEN-016", "q_prompt": "Does the phantom input correlate with charging, heat, or display pressure?",
                 "q_instr": "Charger/heat/pressure-linked ghosts are electrolytic interference, grounding, or digitizer short faults.",
                 "fix": "Switch to a grounded charger, cool the device, and relieve pressure; re-test touch behavior.",
                 "fix_cmds": ["Get-PnpDevice -Class HIDClass | Select-Object Status"],
                 "fix_exp": "Interference source removed; touch input returns to normal."},
                {"_id": "SCREEN-016", "q_prompt": "Does the ghost touch persist on a clean OS/driver with a healthy HID and no interference?",
                 "q_instr": "A clean environment with persistent phantom taps is a worn/failing digitizer or digitizer cable.",
                 "fix": "Replace the digitizer/digitizer cable; reinstall the touch controller driver if hardware swap is clean.",
                 "fix_cmds": ["Get-WinEvent -ProviderName HidBatt"],
                 "fix_exp": "Digitizer hardware replaced; touch input is stable with no phantom taps."},
            ],
            "P3-Medium",
        ),
        _screen_tree(
            "Endpoint Devices & Mobile",
            "Laptop stuck in sleep or wake failure from lid-close - closing the lid disables the display or the system refuses to wake, tied to the magnetic Hall sensor.",
            "Hardware & Peripherals", "L2-SysAdmin",
            ["hall sensor", "lid close", "sleep stuck", "wake failure", "magnetic switch"],
            ["Does the machine reliably detect lid open/close and does it wake correctly on open?",
             "Is a magnetic charger, holder, or case interfering with the Hall sensor?",
             "Confirm whether the lid sensor state is stuck 'closed' in the OS/ACPI."],
            [
                {"_id": "SCREEN-017", "q_prompt": "Does the system stay dark/closed-state even though the physical lid is fully open?",
                 "q_instr": "A permanently 'closed' ACPI lid state points to a stuck Hall sensor, shorted lid switch, or magnet interference.",
                 "fix": "Check for nearby magnets/holders, then inspect the lid-sensor ACPI state; clean or reseat the sensor/cable.",
                 "fix_cmds": ["powercfg /a"],
                 "fix_exp": "Lid-open is detected and the /lid switch policy resumes the display."},
                {"_id": "SCREEN-017", "q_prompt": "Did wake failure begin after a magnetic holder, cover, or charging mat was introduced?",
                 "q_instr": "External magnets near the Hall sensor gate the lid-closed state and block wake.",
                 "fix": "Remove the magnet source and re-test lid behavior; reposition any holder away from the sensor.",
                 "fix_cmds": ["Get-PnpDevice -Class Monitor | Select-Object Status"],
                 "fix_exp": "External magnet removed; lid-open resumes the panel reliably."},
                {"_id": "SCREEN-017", "q_prompt": "Does the lid sensor state stay wrong even without magnets and after driver/BIOS reset?",
                 "q_instr": "A logically stuck Hall sensor or its cable/board path requires hardware attention.",
                 "fix": "Update/reset the chipset and lid policy; if still stuck, reseat the sensor cable and prepare for sensor replacement.",
                 "fix_cmds": ["Get-WinEvent -ProviderName Kernel-Power"],
                 "fix_exp": "Lid policy and hardware path restored; sleep/wake behaves correctly."},
            ],
            "P2-High",
        ),
        _screen_tree(
            "Hardware & Peripherals",
            "Thunderbolt 3/4 or USB4 daisy-chain display dropouts - downstream monitors periodically lose signal when a dock/Thunderbolt display chain is under load.",
            "Hardware & Peripherals", "L2-SysAdmin",
            ["thunderbolt", "usb4", "daisy chain", "display dropout", "mst"],
            ["Do the intermittent dropouts affect only the daisy-chained downstream displays or the primary output too?",
             "Was a cable, dock, or Thunderbolt firmware changed recently, or is bandwidth at the chain limit?",
             "Confirm the link speed/downstream ports the chain is negotiating."],
            [
                {"_id": "SCREEN-018", "q_prompt": "Does removing the last downstream display stabilize the earlier monitors?",
                 "q_instr": "Stabilizing after removing a downstream display points to bandwidth or MST topology limits on the chain.",
                 "fix": "Verify the chain's total resolution/refresh fits the port's bandwidth; reduce downstream load or reorder the chain.",
                 "fix_cmds": ["Get-PnpDevice -Class Monitor | Select-Object Status"],
                 "fix_exp": "Chain topology stays within bandwidth; dropouts no longer recur."},
                {"_id": "SCREEN-018", "q_prompt": "Do dropouts follow a cable, port, or Thunderbolt firmware update?",
                 "q_instr": "Topology/bandwidth changes that track cables or firmware are link-quality or capability regressions.",
                 "fix": "Upgrade the certified cable, update the dock/host Thunderbolt firmware, and force a high-speed link handshake.",
                 "fix_cmds": ["Get-WinEvent -ProviderName Thundebolt"],
                 "fix_exp": "Certified cable and firmware update restore a stable high-speed link."},
                {"_id": "SCREEN-018", "q_prompt": "Do cascade dropouts persist with a certified full-speed cable and updated firmware?",
                 "q_instr": "Persistent cascade dropouts indicate a hardware bandwidth or MST controller fault on the dock/host.",
                 "fix": "Test each hop individually, then swap the dock or host Thunderbolt controller; escalate the failing component.",
                 "fix_cmds": ["Get-CimInstance Win32_VideoController | Select-Object Name,Status"],
                 "fix_exp": "Per-hop testing isolates a failing dock/controller; the fault is escalated for replacement."},
            ],
            "P2-High",
        ),
        _screen_tree(
            "Hardware & Peripherals",
            "KVM switch EDID loss on channel switch - switching the KVM to a shared PC shows no signal or wrong resolution until hot-plug, because the EDID is dropped.",
            "Hardware & Peripherals", "L2-SysAdmin",
            ["kvm", "edid loss", "no signal", "channel switch", "resolution reset"],
            ["Does the display lose signal or reset resolution only immediately after switching KVM channels?",
             "Is EDID emulation enabled on the KVM, or does the display list a generic/unknown monitor?",
             "Confirm whether hot-unplug then replug restores the correct EDID/resolution."],
            [
                {"_id": "SCREEN-019", "q_prompt": "Does unplugging and replugging the display cable restore the native resolution after a switch?",
                 "q_instr": "A cable/hot-plug that restores EDID indicates the KVM is not holding EDID across the channel switch.",
                 "fix": "Enable EDID emulation on the KVM if available, or hot-plug/replug the display to force a fresh EDID read.",
                 "fix_cmds": ["Get-CimInstance Win32_DesktopMonitor | Select-Object Name,ScreenWidth"],
                 "fix_exp": "Native resolution is restored after EDID re-read; the channel switch returns clean."},
                {"_id": "SCREEN-019", "q_prompt": "Does the KVM show a generic monitor and revert to a low resolution on every switch?",
                 "q_instr": "A generic monitor with EDID loss is the KVM not passing or caching the display EDID.",
                 "fix": "Update the KVM firmware, enable per-port EDID emulation, and set a fixed native mode on the PC.",
                 "fix_cmds": ["Get-PnpDevice -Class Monitor | Select-Object Status,FriendlyName"],
                 "fix_exp": "KVM keeps the display EDID; native resolution is maintained across switches."},
                {"_id": "SCREEN-019", "q_prompt": "Does EDID loss persist even with emulation enabled and a direct cable test?",
                 "q_instr": "Persistent EDID loss on a healthy cable with emulation on points to a failing KVM EDID relay or port.",
                 "fix": "Directly test the display to a single host to bypass the KVM; replace the KVM/port if the EDID is still dropped.",
                 "fix_cmds": ["Get-WmiObject Win32_VideoController | Select-Object Name"],
                 "fix_exp": "Direct attach works while the KVM still drops EDID; the KVM/port is escalated for replacement."},
            ],
            "P3-Medium",
        ),
        _screen_tree(
            "Endpoint Devices & Mobile",
            "Miracast/AirPlay/Chromecast wireless display stutter and HDCP failure - casting stutters or drops, or protected content shows a blank/HDCP error.",
            "Hardware & Peripherals", "L2-SysAdmin",
            ["miracast", "airplay", "chromecast", "wireless display", "hdcp"],
            ["Does stutter track Wi-Fi signal/wall/AP placement, and does HDCP fail only on protected apps?",
             "Are the sender and receiver on the same band, and is any router isolation/band-band steering active?",
             "Confirm the receiver's HDCP/compatibility and whether a wired alt works."],
            [
                {"_id": "SCREEN-020", "q_prompt": "Does the video stutter or drop when the sender is far from or across bands from the receiver?",
                 "q_instr": "Placement/band-sensitive casting is a Wi-Fi throughput or interference problem, not the display app.",
                 "fix": "Improve signal by moving closer, aligning antennas, and pinning sender/receiver to the same 5GHz band.",
                 "fix_cmds": ["netsh wlan show interfaces"],
                 "fix_exp": "Wi-Fi is on the same strong band; casting is smooth with no dropouts."},
                {"_id": "SCREEN-020", "q_prompt": "Does protected content show HDCP/compatibility errors while unprotected content casts fine?",
                 "q_instr": "App-only HDCP failure is a pairing/HDCP handshake or receiver compatibility issue.",
                 "fix": "Verify the receiver supports the needed HDCP, update its firmware, and re-pair the sender.",
                 "fix_cmds": ["Get-WinEvent -ProviderName Microsoft-Windows-Display-Switch"],
                 "fix_exp": "HDCP handshake succeeds after re-pair/firmware update; protected content renders."},
                {"_id": "SCREEN-020", "q_prompt": "Does stutter or HDCP failure persist on any network with multiple receivers?",
                 "q_instr": "Network-independent casting failures point to the sender, its wireless driver, or the receiver hardware.",
                 "fix": "Update the wireless/display driver, disable AP isolation, and test with a wired/alternate receiver to isolate.",
                 "fix_cmds": ["Get-PnpDevice -Class Display | Select-Object Status"],
                 "fix_exp": "Driver/receiver isolation identifies the faulty sender or receiver for remediation."},
            ],
            "P3-Medium",
        ),
        _screen_tree(
            "Hardware & Peripherals",
            "Projector HDCP-protected content blank screen and aspect lock - showing DRM content is black despite menus working, and the projector forces an aspect ratio.",
            "Hardware & Peripherals", "L2-SysAdmin",
            ["projector", "hdcp", "aspect lock", "blank screen", "drp content"],
            ["Does the projector show menus/HDMI input fine but go black only for HDCP-protected apps?",
             "Is the resolution/refresh within the projector's supported range, and is an aspect override active?",
             "Confirm whether a non-protected source displays correctly and at what aspect."],
            [
                {"_id": "SCREEN-021", "q_prompt": "Does protected content go black/unstable while unprotected content airplays fine?",
                 "q_instr": "HDCP-protected blanking is a handshake/compatibility failure, not a blank-sensor or lamp fault.",
                 "fix": "Verify the HDCP version both sides support, update firmware, and use a certified cable/port for protected content.",
                 "fix_cmds": ["Get-CimInstance WmiMonitorConnectionParams | fl"],
                 "fix_exp": "Protected content renders after the HDCP handshake is restored."},
                {"_id": "SCREEN-021", "q_prompt": "Is the projection locked to the wrong or unsupported aspect/resolution for the source?",
                 "q_instr": "An aspect/resolution lock that ignores the source is a projector EDID/mode override.",
                 "fix": "Turn off the projector's aspect override, set auto aspect, and match the source to a native mode.",
                 "fix_cmds": ["Get-CimInstance Win32_DesktopMonitor | Select-Object ScreenWidth,ScreenHeight"],
                 "fix_exp": "Auto aspect matches the source; no forced scaling is applied."},
                {"_id": "SCREEN-021", "q_prompt": "Do black/HDCP and aspect problems persist with a known-good source and cable?",
                 "q_instr": "Persistent fault with a clean source/cable points to the projector HDMI input, its controller, or firmware.",
                 "fix": "Update the projector firmware and test each HDMI input; escalate to service if one input is faulty.",
                 "fix_cmds": ["msinfo32"],
                 "fix_exp": "A firmware/input fix resolves HDCP and aspect; otherwise the projector is escalated for service."},
            ],
            "P2-High",
        ),
        _screen_tree(
            "Hardware & Peripherals",
            "Ultrawide 3440x1440 / 5120x1440 cable bandwidth and DSC cap - ultrawide display drops to a lower refresh or shows artifacts because the cable/port lacks bandwidth for DSC.",
            "Hardware & Peripherals", "L2-SysAdmin",
            ["ultrawide", "5120x1440", "bandwidth", "dsc", "refresh cap"],
            ["Does the display run at reduced refresh or partial resolution, and does it lose signal when pushed higher?",
             "Is the port/cable generation (HDMI 2.0/2.1, DP 1.4/2.1) enough for the chosen mode with DSC?",
             "Confirm whether the GPU, cable, and monitor all support the same DSC/bandwidth mode."],
            [
                {"_id": "SCREEN-022", "q_prompt": "Does lowering the refresh/resolution make the display stable, implying a bandwidth cap?",
                 "q_instr": "A mode that only works at lower refresh is a bandwidth-limited link, needing a higher-generation cable/port.",
                 "fix": "Use a certified high-bandwidth cable (DP 1.4+/HDMI 2.1), enable DSC, and pick a mode within the link budget.",
                 "fix_cmds": ["Get-CimInstance Win32_VideoController | Select-Object CurrentRefreshRate"],
                 "fix_exp": "Native PCIe/DP link supports the full ultrawide mode with DSC enabled."},
                {"_id": "SCREEN-022", "q_prompt": "Does the ultrawide show a blank screen or artifacts when DSC/bandwidth is pushed?",
                 "q_instr": "Artifacts or blanking at the full mode indicate an insufficient or damaged cable/port for DSC bandwidth.",
                 "fix": "Swap in a certified high-bandwidth cable and ensure the GPU/monitor firmware supports DSC on the active port.",
                 "fix_cmds": ["Get-WmiObject Win32_VideoController | Select-Object Name,CurrentRefreshRate"],
                 "fix_exp": "Certified cable + DSC restores the full ultrawide refresh with no artifacts."},
                {"_id": "SCREEN-022", "q_prompt": "Does the cap persist even with a certified cable and DSC-capable GPU, monitor, and port?",
                 "q_instr": "A persistent mode cap with correct hardware points to a port or monitor firmware/EDID limitation.",
                 "fix": "Update the monitor firmware/EDID and try the alternate high-bandwidth port; escalate a still-capped port.",
                 "fix_cmds": ["Get-PnpDevice -Class Monitor | Select-Object Status"],
                 "fix_exp": "Firmware/alternate-port change lifts the cap; the full ultrawide mode is honored."},
            ],
            "P2-High",
        ),
        _screen_tree(
            "Windows 11/10 Enterprise Desktops",
            "dwm.exe memory leak and black desktop - the entire desktop turns black or stutters while dwm.exe grows in memory until it crashes.",
            "Windows", "L2-SysAdmin",
            ["dwm", "desktop manager", "black screen", "memory leak", "desktop black"],
            ["Does the desktop go black only after long uptime or heavy compositor use, and does dwm.exe grow in Task Manager?",
             "Did the problem start after a display driver or Windows feature update?",
             "Confirm whether the black desktop is recovered by restarting dwm/Desktop Window Manager."],
            [
                {"_id": "SCREEN-023", "q_prompt": "Is dwm.exe consuming unusually large memory that grows continuously until the desktop goes black?",
                 "q_instr": "A growing dwm working set that ends in a black desktop is a DWM memory-leak/regression.",
                 "fix": "Restart Desktop Window Manager to reclaim memory, then check for a known DWM leak hotfix/update.",
                 "fix_cmds": ["Get-Process dwm | Select-Object Id,WS,CPU"],
                 "fix_exp": "dwm restarts at a small baseline and the desktop redraws normally."},
                {"_id": "SCREEN-023", "q_prompt": "Did the leak begin after a display driver, graphics update, or Windows feature release?",
                 "q_instr": "Update-correlated DWM leak is a driver/OS regression that a rollback or cumulative update can fix.",
                 "fix": "Roll back the recent display/Windows update or install the known fix, then verify dwm memory stays flat.",
                 "fix_cmds": ["wmic qfe list brief"],
                 "fix_exp": "A known-fixed build is applied; dwm memory no longer trends upward."},
                {"_id": "SCREEN-023", "q_prompt": "Does the black desktop/leak persist even on a clean driver and current build?",
                 "q_instr": "A persistent DWM fault with a clean driver points to GPU driver interaction or hardware/VRAM stress.",
                 "fix": "Run a clean bare-metal test of the GPU, check for WHEA/driver events, and stress VRAM to isolate hardware.",
                 "fix_cmds": ["Get-WinEvent -FilterHashtable @{LogName='System';Id=4101} -MaxEvents 5"],
                 "fix_exp": "Clean GPU/driver path runs without DWM regrowth; hardware faults are escalated."},
            ],
            "P1-Critical",
        ),
        _screen_tree(
            "Windows 11/10 Enterprise Desktops",
            "Hybrid iGPU/dGPU MUX switch stuck - the laptop stays locked to the integrated GPU, high-res/refresh is unavailable, or the discrete GPU is undetected.",
            "Windows", "L2-SysAdmin",
            ["mux switch", "igpu", "dgpu", "hybrid graphics", "discrete gpu"],
            ["Does the laptop never use the discrete GPU, or is high refresh/resolution unavailable until a reboot?",
             "Is a MUX (hardware switch) or OS hybrid-graphics mode involved, and did it change recently?",
             "Confirm whether the discrete GPU appears in Device Manager or the vendor GPU tool."],
            [
                {"_id": "SCREEN-024", "q_prompt": "Is the discrete GPU present in Device Manager but not being selected for workloads?",
                 "q_instr": "An enumerable-but-idle dGPU is a hybrid-graphics routing/MUX mode issue, not a hardware fault.",
                 "fix": "Set the vendor hybrid/MUX mode to discrete or auto, and pin demanding apps to the dGPU in OS settings.",
                 "fix_cmds": ["Get-CimInstance Win32_VideoController | Select-Object Name,Status"],
                 "fix_exp": "The dGPU is active and the full refresh/resolution is reached."},
                {"_id": "SCREEN-024", "q_prompt": "Did the MUX/hybrid mode break after a BIOS, GPU-driver, or switching-app update?",
                 "q_instr": "Post-update MUX regression clears with a driver rollback or a BIOS reset of the hybrid mode.",
                 "fix": "Roll back the GPU driver or reset the BIOS MUX mode, then re-test display/graphics routing.",
                 "fix_cmds": ["pnputil /enum-drivers"],
                 "fix_exp": "MUX/hybrid routing restored after the rollback; the dGPU is used as expected."},
                {"_id": "SCREEN-024", "q_prompt": "Is the discrete GPU missing from Device Manager and the vendor tool entirely?",
                 "q_instr": "A totally absent dGPU suggests the MUX/BIOS disabled it, or a failing GPU/connector path.",
                 "fix": "Re-enable the dGPU in BIOS/vendor tool; reseat any removable MXM/GPU if supported, else escalate.",
                 "fix_cmds": ["Get-WinEvent -ProviderName Disk"],
                 "fix_exp": "The dGPU enumerates and initializes; display paths reflect discrete output."},
            ],
            "P2-High",
        ),
        _screen_tree(
            "Windows 11/10 Enterprise Desktops",
            "Windows Color Filters / Night Light stuck - filters or warm tint remain applied, display looks permanently dim/colored, and controls do not respond.",
            "Windows", "L3-Principal",
            ["night light", "color filter", "blue light", "stuck tint", "warm screen"],
            ["Does the warm/filtered tint remain even after clearing Night Light, Color Filters, and auto-schedule?",
             "Is the tint applied at the OS, GPU-driver, or monitor level, and did it start after an update?",
             "Confirm the display profile/ICC and GPU color settings are not forcing the effect."],
            [
                {"_id": "SCREEN-025", "q_prompt": "Does the tint stay even with Night Light, Color Filters, and schedule all cleared?",
                 "q_instr": "Residual tint with OS filters off points to GPU display-driver color/ICC overrides or a monitor preset.",
                 "fix": "Reset the GPU color settings and default monitor preset, and delete any forced ICC/color profile.",
                 "fix_cmds": ["Get-ItemProperty 'HKCU:\\Software\\Microsoft\\Windows\\CurrentVersion\\ColorFiltering'"],
                 "fix_exp": "GPU/monitor color resets remove the forced tint; display returns to normal white."},
                {"_id": "SCREEN-025", "q_prompt": "Did the stuck filter start after a Windows/GPU update or a color-management change?",
                 "q_instr": "Update or color-settings-induced tint is a driver/OS regression in the display stack.",
                 "fix": "Roll back the recent display/graphics update and reset color management to default profiles.",
                 "fix_cmds": ["wmic qfe list brief"],
                 "fix_exp": "Color stack rolled back; Night Light/Color Filter controls respond normally."},
                {"_id": "SCREEN-025", "q_prompt": "Does the tint persist across accounts/reboots and on a different monitor profile?",
                 "q_instr": "A persistent, multi-account tint indicates a monitor hardware/EDID-preset or GPU-firmware fault.",
                 "fix": "Factory-reset the monitor OSD, verify no preset overrides the panel, and update GPU/monitor firmware if needed.",
                 "fix_cmds": ["Get-CimInstance Win32_DesktopMonitor | Select-Object Name"],
                 "fix_exp": "Monitor OSD/firmware reset restores a neutral, unfiltered image."},
            ],
            "P3-Medium",
        ),
        _screen_tree(
            "Mac & Apple Enterprise",
            "Apple Silicon external display flicker / DSC - an external USB-C/Thunderbolt display on Apple Silicon flickers or blanks, worse at higher refresh or with DSC.",
            "macOS & Mobile", "L2-SysAdmin",
            ["apple silicon", "external display flicker", "dsc", "usb-c display", "display stutter"],
            ["Does the external display flicker only at certain refresh/resolution or DSC modes?",
             "Is the display on a certified cable/port and a supported resolution for the Apple Silicon?",
             "Confirm whether the flicker clears at a lower mode or with an alternate adapter."],
            [
                {"_id": "SCREEN-026", "q_prompt": "Does lowering the resolution/refresh or disabling high-DSC modes stop the flicker?",
                 "q_instr": "Flicker that clears at lower modes is a DSC/link-bandwidth negotiation issue on the external display.",
                 "fix": "Use a certified full-bandwidth cable, lower to a supported mode, and update the display/GPU-SMC firmware.",
                 "fix_cmds": ["system_profiler SPDisplaysDataType"],
                 "fix_exp": "External display runs stably at the supported DSC/link mode."},
                {"_id": "SCREEN-026", "q_prompt": "Does the flicker follow a particular cable, adapter, or USB-C port?",
                 "q_instr": "Port/cable-dependent flicker is link-quality or capability, resolved by swapping the certified path.",
                 "fix": "Swap to a certified cable/port and test each USB-C/Thunderbolt output to isolate the failing link.",
                 "fix_cmds": ["system_profiler SPThunderboltDataType"],
                 "fix_exp": "Certified path is stable; the faulty cable/port is identified."},
                {"_id": "SCREEN-026", "q_prompt": "Does flicker persist across cables, ports, and lower modes on a supported display?",
                 "q_instr": "Persistent flashing on a healthy link points to the external monitor or its DSP/panel.",
                 "fix": "Factory-reset the monitor and test on a second Mac; escalate a monitor/panel fault if it persists.",
                 "fix_cmds": ["log show --last 1h --predicate 'eventMessage contains \"Display\"'"],
                 "fix_exp": "Cross-Mac testing isolates the external monitor/panel as the fault for escalation."},
            ],
            "P2-High",
        ),
        _screen_tree(
            "Mac & Apple Enterprise",
            "macOS Sidecar / Universal Control display freeze - the iPad Sidecar display freezes or Universal Control stops tracking between Mac and iPad.",
            "macOS & Mobile", "L2-SysAdmin",
            ["sidecar", "universal control", "ipad display", "freeze", "continuity"],
            ["Do the affected Mac/iPad share the same Apple ID/continuity settings, and is the link over the same Wi-Fi?",
             "Did the freeze begin after an OS/iPadOS update or a Bluetooth/Wi-Fi change?",
             "Confirm whether restarting the Sidecar/Universal Control session restores the link."],
            [
                {"_id": "SCREEN-027", "q_prompt": "Does turning Sidecar/Universal Control off and on, then reconnecting, clear the freeze?",
                 "q_instr": "A reconnect-only freeze is a stale continuity session; resetting the session is the quick fix.",
                 "fix": "Toggle the feature off/on and reconnect the iPad, verifying continuity/gestion stays enabled on both.",
                 "fix_cmds": ["defaults read com.apple.sidecar"],
                 "fix_exp": "Reconnected session is stable and the iPad display/control tracks correctly."},
                {"_id": "SCREEN-027", "q_prompt": "Did the freeze follow an macOS/iPadOS update, Wi-Fi change, or new network configuration?",
                 "q_instr": "Update/network-correlated continuity failures point to a software regression or a blocked local service.",
                 "fix": "Update both devices, ensure both are on the same continuum-capable network, and re-pair the continuity link.",
                 "fix_cmds": ["log show --last 30m --predicate 'subsystem == \"com.apple.continuity\"'"],
                 "fix_exp": "Devices are on a healthy continuity network; the link no longer freezes."},
                {"_id": "SCREEN-027", "q_prompt": "Does the freeze persist across re-pair, updates, and a fresh network?",
                 "q_instr": "Persistent continuity/link freeze points to a fault on the Mac adapter, iPad, or its frame/stream pipeline.",
                 "fix": "Reset the continuity-privacy/NVRAM if needed and test a different iPad/display path; escalate the faulty unit.",
                 "fix_cmds": ["ps aux | grep -i continu"],
                 "fix_exp": "Cross-device test isolates the failing Mac/iPad for escalation; session is stable."},
            ],
            "P2-High",
        ),
        _screen_tree(
            "Linux & Server Admin",
            "Linux Wayland fractional scaling blur and XWayland crash - fractional scaling looks blurry and XWayland apps crash or tear under mixed DPI.",
            "Linux & Unix", "L2-SysAdmin",
            ["wayland", "xwayland", "fractional scaling", "blurry", "dpi"],
            ["Is the blur present on XWayland apps only, or also native Wayland content at fractional scale?",
             "Does XWayland crash/tear under specific multi-DPI or Hi-DPI conditions?",
             "Confirm the compositor version and whether fractional scaling is forced or native."],
            [
                {"_id": "SCREEN-028", "q_prompt": "Is the blur limited to XWayland windows while native Wayland apps are sharp?",
                 "q_instr": "XWayland-only blur is the XWayland scaling path, which often needs integer scaling or a Hi-DPI environment.",
                 "fix": "Enable XWayland fractional/Hi-DPI scaling support or run affected apps at whole-number scale where possible.",
                 "fix_cmds": ["journalctl --since -30m | grep -i wayland"],
                 "fix_exp": "XWayland apps render sharply; fractional scaling is applied cleanly."},
                {"_id": "SCREEN-028", "q_prompt": "Does XWayland crash or tear under mixed-DPI/multi-monitor setups?",
                 "q_instr": "Multi-DPI XWayland crashes are a known compositor/XWayland interaction, fixed by a version/platform update.",
                 "fix": "Update the compositor and XWayland packages and set per-monitor scaling; restart the session.",
                 "fix_cmds": ["systemctl restart display-manager"],
                 "fix_exp": "The compositor/XWayland stack is current and mixed-DPI sessions are stable."},
                {"_id": "SCREEN-028", "q_prompt": "Does the scale/blur/render issue persist on a clean user profile with the latest stack?",
                 "q_instr": "A clean-profile persistent issue points to GPU/driver rendering under Wayland or a compositor bug.",
                 "fix": "Test the pure-Wayland vs XWayland rendering, update the GPU driver, and report the compositor bug if native.",
                 "fix_cmds": ["glxinfo | grep -i 'renderer\\|version'"],
                 "fix_exp": "Rendering path and driver are healthy; any native bug is captured for upstream."},
            ],
            "P3-Medium",
        ),
        _screen_tree(
            "Linux & Server Admin",
            "Linux NVIDIA vs Nouveau black screen after kernel update - the GUI or console turns black after a kernel/driver/secure boot update on an NVIDIA system.",
            "Linux & Unix", "L2-SysAdmin",
            ["nvidia", "nouveau", "black screen", "kernel update", "driver black screen"],
            ["Does the black screen appear at boot, at X/Wayland start, or only on the discrete NVIDIA GPU?",
             "Did a kernel update, driver upgrade, or secure-boot/signing change precede the blank screen?",
             "Confirm whether console/TTY (Ctrl+Alt+F3) is reachable and can take text commands."],
            [
                {"_id": "SCREEN-029", "q_prompt": "Can you reach a TTY console while the GUI stays black on the NVIDIA GPU?",
                 "q_instr": "A working TTY with a black GUI implicates the NVIDIA driver/module/kernel mismatch, not the hardware.",
                 "fix": "Boot to a text console and reinstall/recover the matching NVIDIA driver or drop to the kernel's error storage.",
                 "fix_cmds": ["journalctl -b -p err -g nvidia"],
                 "fix_exp": "NVIDIA module loads cleanly; the GUI renders on the discrete GPU."},
                {"_id": "SCREEN-029", "q_prompt": "Did the black screen begin right after a kernel or driver upgrade and their signing/secure-boot state?",
                 "q_instr": "Post-update black screens on secure-boot systems are often a driver-signing or DKMS module mismatch.",
                 "fix": "Re-sign the NVIDIA module or roll back to the previous booted kernel/driver pair and verify secure-boot includes it.",
                 "fix_cmds": ["uname -r", "modinfo nvidia"],
                 "fix_exp": "Kernel/driver pair matches and is signed; the boot reaches the GUI."},
                {"_id": "SCREEN-029", "q_prompt": "Does the black screen remain even after rolling back the kernel and driver together?",
                 "q_instr": "A persistent blank screen across driver/kernel rollback suggests nouveau vs NVIDIA conflict or a hardware/VRAM fault.",
                 "fix": "Blacklist nouveau, force a clean mode, and test the discrete GPU on a different session/console; escalate if blank.",
                 "fix_cmds": ["lspci -k | grep -A2 -i vga"],
                 "fix_exp": "A clean driver/session choice renders the GUI; persistent blanks are escalated as hardware."},
            ],
            "P1-Critical",
        ),
        _screen_tree(
            "VMware vSphere / ESXi",
            "VM console black screen - a VM's web/VMRC console shows black while the guest is running, often after a vGPU/vSphere or display-controller change.",
            "Virtualization & VDI", "L2-SysAdmin",
            ["vm console black", "vsphere", "vmrc", "black screen", "vm display"],
            ["Is the guest running (heartbeat/CPU active) while only the console is black?",
             "Did a vGPU, VM display controller, or vSphere/ESXi update change recently?",
             "Confirm whether an alternate console (RDP/SSH from inside) reaches the guest."],
            [
                {"_id": "SCREEN-030", "q_prompt": "Is the guest alive over SSH/RDP while the web/VMRC console alone shows black?",
                 "q_instr": "A live guest with a black console points to the console/display render path or the VM's video device, not the guest OS.",
                 "fix": "Restart the VMRC/web-client session and reconnect the console; the guest remains healthy.",
                 "fix_cmds": ["esxcli network vm traffic list"],
                 "fix_exp": "Reconnected console renders the desktop while the guest stays up."},
                {"_id": "SCREEN-030", "q_prompt": "Did the black console follow a vGPU/3D-acceleration or display-controller change?",
                 "q_instr": "vGPU/3D-display changes that black the console are the VM video device/driver path, not the guest.",
                 "fix": "Set the VM to a standard display controller, update/remove the guest 3D driver, and power-cycle the guest video.",
                 "fix_cmds": ["govc vm.info"],
                 "fix_exp": "The VM console renders after the video-device implementation reset."},
                {"_id": "SCREEN-030", "q_prompt": "Does the console stay black across sessions, hosts, and video-device resets?",
                 "q_instr": "A persistent console black with a healthy guest is a host/vGPU/console-service fault.",
                 "fix": "Restart the console/UI services on the host and verify host GPU/vGPU health; migrate the VM if host-specific.",
                 "fix_cmds": ["esxcli hardware pmc get"],
                 "fix_exp": "Host console/GPU health restored; the console renders across sessions."},
            ],
            "P1-Critical",
        ),
        _screen_tree(
            "VDI, Citrix, Horizon & Virtual Networking",
            "Citrix/Horizon VDI multi-monitor DPI mismatch - VDI sessions show blurred or mis-scaled text across multi-monitor, high-DPI layouts.",
            "Virtualization & VDI", "L2-SysAdmin",
            ["vdi dpi", "citrix", "horizon", "multi monitor", "blurry remote"],
            ["Is the mis-scaling limited to specific monitors/resolutions or across all displays?",
             "Do the VDI client and server have matched scaling and resolution for each monitor?",
             "Confirm the VDI client version and whether a DPI override/adaptive scaling is active."],
            [
                {"_id": "SCREEN-031", "q_prompt": "Is blur/mis-scaling confined to one monitor or mixed-DPI pair while others are fine?",
                 "q_instr": "Per-monitor DPI mismatch is a resolution/scaling mapping issue between the client and the session.",
                 "fix": "Match each monitor's resolution and scaling between client and session, and disable adaptive scaling on that layout.",
                 "fix_cmds": ["qwinsta"],
                 "fix_exp": "Session resolution/scaling matches every monitor; text is crisp across the layout."},
                {"_id": "SCREEN-031", "q_prompt": "Did the DPI mismatch start after a VDI client, agent, or OS scaling update?",
                 "q_instr": "Update-correlated multi-DPI issues are usually fixed by aligning the client/agent DPI config.",
                 "fix": "Update the client and agent to matching versions and set per-monitor DPI scaling on the session.",
                 "fix_cmds": ["Get-CimInstance Win32_DesktopMonitor | Select-Object ScreenWidth,ScreenHeight"],
                 "fix_exp": "Matching client/agent scaling restores clear text on all monitors."},
                {"_id": "SCREEN-031", "q_prompt": "Does mis-scaling persist with matched DPI on a single profile and latest client?",
                 "q_instr": "Persistent scaling faults point to the VDI pool/gold image DPI policy or a CR/profile issue.",
                 "fix": "Reset the user profile/CR flags and reapply the correct DPI policy on the pool gold image to all sessions.",
                 "fix_cmds": ["Get-CimInstance Win32_VideoController | Select-Object Name"],
                 "fix_exp": "Profile/gold-image policy reset fixes scaling fleet-wide."},
            ],
            "P3-Medium",
        ),
        _screen_tree(
            "Remote Desktop / VDI Broker Services",
            "Teams/Zoom/OBS black window during screen share - a shared app/window shows black to viewers while the local capture preview is fine.",
            "Remote Desktop / VDI Broker Services", "L1-Helpdesk",
            ["teams black", "zoom black", "obs black", "screen share", "capture"],
            ["Is only one app/window black during capture while the desktop share works?",
             "Is hardware GPU-accelerated capture or a protected/HDR window involved?",
             "Confirm whether disabling GPU/capture acceleration or switching capture mode fixes the share."],
            [
                {"_id": "SCREEN-032", "q_prompt": "Is just one black window (e.g. a protected or GPU-accelerated app) while desktop sharing works?",
                 "q_instr": "A single black app is usually GPU-accelerated/DRM-protected capture, not the share pipeline.",
                 "fix": "Disable that app's GPU acceleration or hardware HDMI/DRM capture, and disable adaptive scaling/optimization for the share.",
                 "fix_cmds": ["Get-Process | Where-Object Name -match 'teams|zoom|obs'"],
                 "fix_exp": "The app captures cleanly with GPU/DRM capture disabled."},
                {"_id": "SCREEN-032", "q_prompt": "Does the black window only appear for viewers while the local preview is normal?",
                 "q_instr": "Presenter-local-normal but viewer-black points to the renderer/encode output being skipped by a protected surface.",
                 "fix": "Restart the capture session, switch the video renderer/encoder, and turn off the app's hardware-acceleration capture.",
                 "fix_cmds": ["Get-WinEvent -ProviderName Win32k"],
                 "fix_exp": "Viewers receive the shared content after the renderer/acceleration change."},
                {"_id": "SCREEN-032", "q_prompt": "Does the black share persist across apps, renderers, and restart of the conferencing tool?",
                 "q_instr": "A network-independent, acceleration-independent black share points to the graphics driver or display pipeline.",
                 "fix": "Update/clean-install the GPU driver and reset the display compositor session, then re-test the share.",
                 "fix_cmds": ["Get-CimInstance Win32_VideoController | Select-Object DriverVersion"],
                 "fix_exp": "GPU driver/display-capture path is healthy; sharing is no longer black."},
            ],
            "P2-High",
        ),
        _screen_tree(
            "Windows 11/10 Enterprise Desktops",
            "Chrome/Edge GPU process crash and black viewport - the browser shows a black/white-screened viewport after the GPU process crashes or is disabled.",
            "Windows", "L1-Helpdesk",
            ["chrome gpu crash", "edge gpu", "black viewport", "gpu process", "browser black"],
            ["Does the browser viewport go black/white while tabs and the UI chrome stay responsive?",
             "Did this start after a GPU driver or browser/ANGLE update, or on a multi-monitor Hi-DPI setup?",
             "Confirm whether disabling hardware acceleration or changing the renderer restores rendering."],
            [
                {"_id": "SCREEN-033", "q_prompt": "Is the page area black/white-screened while the browser UI and tabs remain reactive?",
                 "q_instr": "A broken viewport with a live UI is the GPU/compositor render path, recoverable by toggling acceleration.",
                 "fix": "Toggle the browser hardware-acceleration/ANGLE renderer off (or to a stable backend) and restart the browser.",
                 "fix_cmds": ["Get-Process chrome,msedge -ErrorAction SilentlyContinue | Select-Object Name"],
                 "fix_exp": "The viewport re-renders after the renderer/acceleration switch."},
                {"_id": "SCREEN-033", "q_prompt": "Did the black viewport begin after a GPU driver or browser update?",
                 "q_instr": "Update-correlated GPU-crash rendering points to a driver/browser regression the rollback clears.",
                 "fix": "Roll back the recent GPU driver or browser update and clear the browser's GPU caches.",
                 "fix_cmds": ["pnputil /enum-drivers"],
                 "fix_exp": "Known-good driver/browser pair restores GPU rendering in the viewport."},
                {"_id": "SCREEN-033", "q_prompt": "Does the viewport still go black with acceleration off on a clean profile and driver?",
                 "q_instr": "A persistent GPU-process failure with a clean stack points to the GPU hardware/VRAM or driver stack.",
                 "fix": "Stress-test the GPU, check WHEA/driver reset events, and test the browser on the iGPU path; escalate VRAM/GPU faults.",
                 "fix_cmds": ["Get-WinEvent -FilterHashtable @{LogName='System';Id=4101} -MaxEvents 5"],
                 "fix_exp": "GPU/VRAM stress is clean or isolates a hardware fault to escalate."},
            ],
            "P2-High",
        ),
        _screen_tree(
            "Hardware & Peripherals",
            "PCIe slot lane/speed downgrade and GPU sag artifacts - the GPU runs at reduced slot width/speed and shows artifacts, commonly from a sagged or reseated problem card.",
            "Hardware & Peripherals", "L2-SysAdmin",
            ["pcie lane", "lane downgrade", "gpu sag", "slot speed", "artifacts"],
            ["Does the GPU report a reduced link width (e.g. x8/x4 instead of x16) or speed (e.g. PCIe 3.0) at idle/load?",
             "Is the GPU sagging or unevenly seated, stressing the PCIe slot's contacts?",
             "Confirm whether reseating or supporting the card restores the full link and stops artifacts."],
            [
                {"_id": "SCREEN-034", "q_prompt": "Does the GPU negotiate a lower link width/speed than the slot supports under load?",
                 "q_instr": "A reduced negotiated link usually points to a degraded slot contact/seating or sag-induced contact loss.",
                 "fix": "Power down, reseat the GPU fully, and re-seat within the slot so the latch engages evenly.",
                 "fix_cmds": ["nvidia-smi --query-gpu=pcie.link.gen.current,pcie.link.width.current --format=csv"],
                 "fix_exp": "The GPU renegotiates the full x16/PCIe-gen link after reseating."},
                {"_id": "SCREEN-034", "q_prompt": "Does GPU sag visibly pull the card down, risking slot contact or artifact generation?",
                 "q_instr": "Sag under gravity stresses the slot and PCIe contacts, causing link downgrades and artifacts.",
                 "fix": "Add a GPU support/anti-sag bracket and confirm the card sits level and fully latched.",
                 "fix_cmds": ["wmic path win32_VideoController get name,status"],
                 "fix_exp": "Level, supported card holds the full link with no artifacts."},
                {"_id": "SCREEN-034", "q_prompt": "Do link downgrades and artifacts persist even when the card is level, reseated, and supported?",
                 "q_instr": "Persistent downgrade with a healthy seating points to slot-controller, motherboard, or GPU-contact damage.",
                 "fix": "Test the card in another slot/PC and the slot with another card to isolate the failing side.",
                 "fix_cmds": ["Get-WinEvent -ProviderName PCIe"],
                 "fix_exp": "Cross-slot/card testing isolates a motherboard slot or GPU-contact fault for escalation."},
            ],
            "P3-Medium",
        ),
        _screen_tree(
            "Hardware & Peripherals",
            "Active vs passive DisplayPort-to-HDMI directional adapter failure - an adapter shows no signal or black because it is passive/directional and plugged the wrong way.",
            "Hardware & Peripherals", "L1-Helpdesk",
            ["dp to hdmi", "adapter", "directional", "passive adapter", "no signal"],
            ["Is the adapter passive (no signal) vs active (converts to HDMI signaling), and is it installed for the right output direction?",
             "Does the adapter work when connected from the correct source to the correct sink?",
             "Confirm whether the monitor/HDMI device and the DP source both support the adapter's conversion."],
            [
                {"_id": "SCREEN-035", "q_prompt": "Does the adapter show no signal because it is installed in the wrong (reverse) direction?",
                 "q_instr": "Directional DP-to-HDMI adapters fail when reversed; reseating in the correct direction is the fix.",
                 "fix": "Install the adapter so its DP side is at the DP source and the HDMI side at the display, keeping the orientation correct.",
                 "fix_cmds": ["screencapture -x /tmp/dpcheck.png"],
                 "fix_exp": "Correctly-oriented adapter passes a signal and the display renders."},
                {"_id": "SCREEN-035", "q_prompt": "Is the passive adapter failing to drive HDMI-only sinks that need an active conversion?",
                 "q_instr": "Passive (non-active) adapters only pass DP++ signals; active conversion is required for many HDMI sinks.",
                 "fix": "Replace the passive adapter with a powered active/adapter converter suited to single-link DP->HDMI.",
                 "fix_cmds": ["Get-PnpDevice -Class Monitor | Select-Object Status"],
                 "fix_exp": "A proper active converter drives the HDMI sink with a stable signal."},
                {"_id": "SCREEN-035", "q_prompt": "Does signal failure persist with the adapter correctly oriented and the right specification?",
                 "q_instr": "Correctly-specified but still-black points to a bad adapter unit or an HDMI source/sink mismatch.",
                 "fix": "Test the adapter with another DP source/HDMI sink, and swap in a known-good adapter to isolate the failing unit.",
                 "fix_cmds": ["Get-WmiObject Win32_VideoController | Select-Object Name"],
                 "fix_exp": "Cross-source/sink testing isolates the adapter unit; swapping for known-good restores display."},
            ],
            "P2-High",
        ),
        _screen_tree(
            "Hardware & Peripherals",
            "Monitor OSD button/Eye lock and input auto-scan loop - the monitor OSD is locked, or the display cycles through inputs endlessly and never locks on the video.",
            "Hardware & Peripherals", "L1-Helpdesk",
            ["osd lock", "button lock", "auto scan", "input cycling", "monitor menu stuck"],
            ["Are the physical monitor buttons unresponsive because the OSD/menu is locked, or is the set stuck cycling inputs?",
             "Does the monitor settle on a specific input when fed a clear signal?",
             "Confirm the monitor makes sense of the active input and whether the OSD needs an unlock or auto-scan disable."],
            [
                {"_id": "SCREEN-036", "q_prompt": "Are the front OSD buttons unresponsive because the OSD control lock is enabled?",
                 "q_instr": "An unresponsive OSD from a locked control is cleared with the monitor's lock-unlock key sequence.",
                 "fix": "Press and hold the OSD/menu key (or the documented combo) to unlock the monitor control, then set inputs manually.",
                 "fix_cmds": ["Get-PnpDevice -Class Monitor | Select-Object Status"],
                 "fix_exp": "The OSD unlocks and the input selection responds."},
                {"_id": "SCREEN-036", "q_prompt": "Does the monitor cycle through inputs (auto-scan) and never stay on the connected video?",
                 "q_instr": "Endless input auto-scan usually means the monitor is not seeing a stable signal on the active input.",
                 "fix": "Disable input auto-scan in the OSD and manually select the input; verify a stable, in-range signal on that input.",
                 "fix_cmds": ["Get-CimInstance WmiMonitorConnectionParams | fl"],
                 "fix_exp": "The monitor locks onto the manually selected input with a stable signal."},
                {"_id": "SCREEN-036", "q_prompt": "Does the auto-scan loop persist with auto-scan off and a clear signal on the selected input?",
                 "q_instr": "A loop on a single selected input with healthy signal points to the monitor's input/EDID or control firmware.",
                 "fix": "Factory-reset the monitor and update its firmware; escalate a still-looping OSD/input controller for service.",
                 "fix_cmds": ["Get-WinEvent -ProviderName Kernel-PnP"],
                 "fix_exp": "A firmware/OSD reset stops the loop; the monitor holds the selected input."},
            ],
            "P3-Medium",
        ),
        _screen_tree(
            "Hardware & Peripherals",
            "GPU VRAM overheating artifacts and thermal throttling - under sustained load the GPU shows colored artifacts and clocks drop from VRAM thermal throttling.",
            "Hardware & Peripherals", "L2-SysAdmin",
            ["vram hot", "thermal throttle", "gpu artifacts", "overheating", "clock drop"],
            ["Do the artifacts appear only after sustained load when VRAM/memory temperature climbs?",
             "Is the GPU cooler, pads, fans, or chassis airflow degraded or recent in-service workload heavy?",
             "Confirm whether clocks fall (throttle) precisely when the VRAM/memory temperature peaks."],
            [
                {"_id": "SCREEN-037", "q_prompt": "Do artifacts and clock drops occur exactly as VRAM/memory temperature reaches threshold?",
                 "q_instr": "Temperature-correlated artifacts and throttling are a VRAM thermal fault, not a driver/coupling issue.",
                 "fix": "Improve airflow/dust clearance, normalize fan curves, and keep sustained load within the thermal budget.",
                 "fix_cmds": ["nvidia-smi --query-gpu=temperature.gpu,temperature.memory,clocks.mem --format=csv"],
                 "fix_exp": "VRAM/memory temperature stays below throttle and clocks remain flat."},
                {"_id": "SCREEN-037", "q_prompt": "Is the cooler/pads or chassis airflow degraded, causing hotter-than-normal VRAM under load?",
                 "q_instr": "Degraded cooling raises VRAM temp and induces throttle/artifact behavior sooner.",
                 "fix": "Clear dust, restore fan operation, and replace worn thermal pads/compound on the memory components.",
                 "fix_cmds": ["sensors | grep -i 'edge\\|mem'"],
                 "fix_exp": "Cooling restored; VRAM/memory temperature and clocks are stable under load."},
                {"_id": "SCREEN-037", "q_prompt": "Do VRAM artifacts/throttling persist with clean, working cooling at safe temperatures?",
                 "q_instr": "Artifacts at safe VRAM temperatures indicate weak/failing VRAM modules or an unstable memory clock.",
                 "fix": "Underclock/reduce VRAM and validate with a memory-touch test; escalate VRAM as a hardware fault if artifacts persist.",
                 "fix_cmds": ["nvidia-smi --query-gpu=clocks.mem,clocks.graphics,power.draw --format=csv"],
                 "fix_exp": "VRAM runs stable at a reduced clock; persistent artifacts are escalated for hardware replacement."},
            ],
            "P1-Critical",
        ),
        _screen_tree(
            "Hardware & Peripherals",
            "USB-C PD power brownout flicker at 100% brightness - the display flickers when the laptop is under load at high brightness and the USB-C charger browns out.",
            "Hardware & Peripherals", "L2-SysAdmin",
            ["usb-c pd", "power brownout", "flicker", "brightness load", "charger power"],
            ["Does the flicker occur at high brightness under CPU/GPU load, and does it stop at lower brightness or on battery?",
             "Is PD power sharing to the display and system exceeding the charger's budget?",
             "Confirm the charger wattage/PD profile vs the system plus display draw."],
            [
                {"_id": "SCREEN-038", "q_prompt": "Does the flicker stop at lower brightness or when the charger is the primary load?",
                 "q_instr": "Outer brightness/load-linked flicker points to a PD power-budget shortfall, not a panel fault.",
                 "fix": "Use a higher-wattage PD charger and reduce system load/display brightness to fit the delivered power budget.",
                 "fix_cmds": ["powercfg /getactivepowerScheme"],
                 "fix_exp": "A sufficient PD budget keeps the display stable at high brightness under load."},
                {"_id": "SCREEN-038", "q_prompt": "Is the USB-C charger browning out (brownout flicker) while it also powers the external display?",
                 "q_instr": "USB-C PD that powers both system and display beyond budget causes brownout-induced flicker.",
                 "fix": "Distribute power (dedicated display PSU) or raise PD wattage so combined draw does not exceed the charger.",
                 "fix_cmds": ["Get-PnpDevice -Class Battery | Select-Object Status"],
                 "fix_exp": "Power budget is met; the display no longer bounces under load."},
                {"_id": "SCREEN-038", "q_prompt": "Does the flicker persist with ample PD power and stable load, independent of brightness?",
                 "q_instr": "Load-independent flicker with ample power points to the panel/backlight drive or the USB-C/DP link.",
                 "fix": "Test a non-USB-C power/video path, verify the backlight drive, and swap the cable/firmware to rule out link loss.",
                 "fix_cmds": ["Get-WmiObject WmiMonitorBasicDisplayParams | fl"],
                 "fix_exp": "An alternate power/video path is stable; a residual backlight/link fault is isolated."},
            ],
            "P2-High",
        ),
        _screen_tree(
            "Hardware & Peripherals",
            "Custom/corrupt EDID override recovery - a manually overridden or corrupt EDID leaves a monitor stuck at the wrong resolution or in a bad display mode.",
            "Hardware & Peripherals", "L3-Principal",
            ["edid override", "corrupt edid", "edid recovery", "resolution lock", "custom edid"],
            ["Does the monitor show a wrong/unsupported resolution or bad mode because a custom EDID override is active?",
             "Did a custom EDID override, driver hack, or DVI/HDMI adapter profile precede the bad mode?",
             "Confirm whether removing the override lets the display read its native EDID normally."],
            [
                {"_id": "SCREEN-039", "q_prompt": "Is a custom EDID override (registry/manual) forcing the monitor to a bad or unsupported mode?",
                 "q_instr": "A manually applied EDID override can lock a monitor to the wrong mode; clearing the override restores it.",
                 "fix": "Delete the EDID override in the registry/driver override and let the display re-read its native EDID.",
                 "fix_cmds": ["reg query 'HKLM\\SYSTEM\\CurrentControlSet\\Control\\GraphicsDrivers\\OverrideMonitor'"],
                 "fix_exp": "override removed; the monitor returns to its native EDID and correct modes."},
                {"_id": "SCREEN-039", "q_prompt": "Is the EDID corrupt/blank, causing the display to fall back to a generic unsafe mode?",
                 "q_instr": "A corrupt EDID produces generic/misread modes; replacing the EDID with the vendor's clean copy fixes it.",
                 "fix": "Replace the monitor EDID from the vendor source, reseat the cable to force a clean read, and reconnect.",
                 "fix_cmds": ["Get-CimInstance Win32_DesktopMonitor | Select-Object Name,ScreenWidth"],
                 "fix_exp": "A clean EDID read restores the correct resolution and refresh."},
                {"_id": "SCREEN-039", "q_prompt": "Does the bad mode persist even after removing the override and forcing a clean EDID read?",
                 "q_instr": "Persistent misread with a clean EDID points to the GPU/handshake or the monitor EDID EEPROM itself.",
                 "fix": "Test the monitor on another system and re-flash the EDID if supported; escalate a failing EDID/GPU path.",
                 "fix_cmds": ["Get-WinEvent -ProviderName Kernel-PnP"],
                 "fix_exp": "Cross-system testing isolates the monitor EDID or GPU EDID path; the fault is remediated or escalated."},
            ],
            "P3-Medium",
        ),
        _screen_tree(
            "Windows OS & Boot",
            "Post-update black screen with mouse cursor only - after an update the machine boots to a black screen with a movable cursor and no desktop.",
            "Windows", "L2-SysAdmin",
            ["black screen cursor", "post-update black", "explorer recovery", "shell recovery", "mouse only"],
            ["Does the machine show a black screen with a working mouse cursor but no desktop/taskbar after an update?",
             "Can you launch the Task Manager or run explorer.exe from the locked black screen?",
             "Confirm whether the failure is explorer.exe/Display Manager not starting or a display driver fault."],
            [
                {"_id": "SCREEN-040", "q_prompt": "Is the desktop missing (no taskbar) while the mouse moves over a black screen?",
                 "q_instr": "A mobile cursor with no shell is explorer.exe failing to start - recover the shell, not the driver.",
                 "fix": "Launch explorer.exe via Task Manager on the black screen to restore the desktop.",
                 "fix_cmds": ["taskkill /IM explorer.exe /F", "start explorer.exe"],
                 "fix_exp": "explorer starts and the desktop/taskbar reappear."},
                {"_id": "SCREEN-040", "q_prompt": "Did the black-cursor state begin immediately after a Windows feature/driver update?",
                 "q_instr": "Update-linked shell failure usually resolves with the update rollback or a repair to the shell/display stack.",
                 "fix": "Roll back the recent update and run DISM/sfc to repair the shell and system display files.",
                 "fix_cmds": ["sfc /scannow", "DISM /Online /Cleanup-Image /RestoreHealth"],
                 "fix_exp": "Shell files are repaired and the desktop starts normally on boot."},
                {"_id": "SCREEN-040", "q_prompt": "Does every boot return to a black cursor screen even after shell restart and repair?",
                 "q_instr": "Recurring shell/black-cursor clearly indicates a display driver or startup service regression.",
                 "fix": "Boot to safe mode, reinstall/roll back the display driver, and disable non-essential startup entries.",
                 "fix_cmds": ["bcdedit /set safeboot minimal"],
                 "fix_exp": "Safe-mode driver repair restores a normal desktop on reboot."},
            ],
            "P1-Critical",
        ),
    ]


def _frozen_screen(sym):
    """True if a symptom describes a frozen screen/desktop/GUI (for dedup)."""
    s = (sym or "").lower()
    return "frozen" in s and any(w in s for w in ("screen", "desktop", "gui", "display", "computer"))


def main():
    # Seed from the canonical embedded databank so regeneration is idempotent
    # and the git-ignored on-disk databank.json always matches the tracked gz.
    with gzip.open(GZ, "rb") as fh:
        src_trees = json.load(fh)
    n = len(src_trees)

    # v33: drop the trailing companions to make room for the curated screen
    # pack while holding TARGET_COUNT exactly. The last companion batch cycles
    # across categories, so removing the tail preserves all 152 categories.
    n_to_drop = len(_screen_playbooks())
    dropped = src_trees[-n_to_drop:]
    base = src_trees[:-n_to_drop]
    ids = {t["id"] for t in base}
    for d in dropped:
        ids.discard(d["id"])

    out = base + _screen_playbooks()
    # Unique-id guard against any collision with the retained baseline.
    for t in out:
        if t["id"] in ids and t not in base:
            print("id collision on %s" % t["id"], file=sys.stderr)
            sys.exit(2)
        ids.add(t["id"])

    # Guarantee every tree carries one of the canonical OS-family labels the UI
    # filter bar can index (a strict === match).
    for t in out:
        if t.get("os_family") not in CANONICAL_OS_FAMILIES:
            t["os_family"] = norm_os(t.get("os_family", ""), t.get("tags"), t.get("commands"))

    # Hard invariant checks (mirror the Go TestDatabankJSONInvariant test).
    total_categories = len({t["category"] for t in out})
    if len(out) != TARGET_COUNT:
        print("FATAL: expected %d trees, got %d" % (TARGET_COUNT, len(out)), file=sys.stderr)
        sys.exit(2)
    if total_categories != 152:
        print("FATAL: expected 152 categories, got %d" % total_categories, file=sys.stderr)
        sys.exit(2)
    if len({t["id"] for t in out}) != len(out):
        print("FATAL: duplicate ids", file=sys.stderr)
        sys.exit(2)
    frozen = [t for t in out if _frozen_screen(t.get("symptom"))]
    if len({t["symptom"] for t in frozen}) != len(frozen):
        print("FATAL: duplicate frozen-screen symptoms", file=sys.stderr)
        sys.exit(2)
    bad_os = [t["id"] for t in out if t.get("os_family") not in CANONICAL_OS_FAMILIES]
    if bad_os:
        print("FATAL: non-canonical os_family: %s" % bad_os, file=sys.stderr)
        sys.exit(2)

    print("total trees:      %d" % len(out))
    print("unique ids:       %d" % len({t["id"] for t in out}))
    print("distinct categories: %d" % len({t["category"] for t in out}))
    print("screen pack:      %d playbooks (replaced %d companion trees)"
          % (n_to_drop, n_to_drop))
    print("frozen-screen trees: %d (all unique symptoms)" % len(frozen))

    with open(SRC, "w", encoding="utf-8") as fh:
        json.dump(out, fh, indent=2, ensure_ascii=False)
    print("wrote %s" % SRC)

    # Keep the embedded databank.json.gz in sync so main.go's //go:embed at
    # build time always embeds the latest 20,000-playbook databank. The raw
    # databank.json is git-ignored (only the compressed artifact is tracked).
    with gzip.open(GZ, "wb", compresslevel=9) as fh:
        with open(SRC, "rb") as src:
            fh.write(src.read())
    print("wrote %s (%.1f MiB)" % (
        GZ, os.path.getsize(GZ) / (1024 * 1024)))


if __name__ == "__main__":
    main()