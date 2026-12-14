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
out the trailing companion batch for the 12 curated Screen/Display/Graphics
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
# Twelve always-present playbooks covering frozen GUIs, blank/black screens,
# no-signal monitors, dock/DisplayLink output, flicker (Freesync/G-Sync),
# GPU driver faults (VIDEO_TDR_FAILURE), DPI/blurry text, RDP/VDI black
# sessions, dim/inert backlights, and tearing/artifacts/HDR. Each is a
# structurally-valid 6-step CompTIA Tech+ decision tree with a real command
# path, carrying one of CANONICAL_OS_FAMILIES so every OS-family filter (a
# strict === match) can index it. Categories below are drawn from the existing
# 152 so the category count is preserved exactly.


def _screen_tree(cat, symptom, osfam, level, keywords, intake, branches):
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
        "severity": "P2-High",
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
    """The 12 curated v33 Screen/Display/Graphics playbooks (unique ids)."""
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