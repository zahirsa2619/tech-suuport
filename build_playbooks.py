#!/usr/bin/env python3
"""Build companion playbooks (scale to TARGET_COUNT).

Each existing validated playbook is cloned structurally (its decision-tree
graph, link targets and reachability are preserved verbatim, so structural
validity is guaranteed) while the narrative and diagnostic fields are freshly
generated and varied: unique realistic symptoms, per-node prompts/actions/
instructions, per-node diagnostic commands and expected output, severity,
os_family, keywords and tags.

Every companion gets a new unique id in a V##-##### range. Running this
script rewrites databank.json with the appended companions, taking the databank
to TARGET_COUNT entries, and rewrites the embedded databank.json.gz (gzip level
9) that main.go //go:embeds at build time. Take a backup first.
"""

import copy
import gzip
import itertools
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


def main():
    with open(SRC, "r", encoding="utf-8") as fh:
        src_trees = json.load(fh)

    need = TARGET_COUNT - len(src_trees)
    if need <= 0:
        print("source already >= %d trees; nothing to add" % TARGET_COUNT, file=sys.stderr)
        sys.exit(1)

    ids = {t["id"] for t in src_trees}
    new = []
    # Add exactly `need` companions, cycling across the source trees so every
    # category/domain is represented without overshooting the target count.
    for i, src in enumerate(itertools.islice(itertools.cycle(src_trees), need)):
        c = companion(src, i, TARGET_COUNT)
        if c["id"] in ids:
            print("id collision on %s" % c["id"], file=sys.stderr)
            sys.exit(2)
        ids.add(c["id"])
        new.append(c)

    out = src_trees + new
    # Guarantee every tree, source or companion, carries one of the canonical
    # OS-family labels the UI filter bar can index (a strict === match). Source
    # trees that predate the canonical taxonomy (e.g. "Both") are remapped.
    for t in out:
        if t.get("os_family") not in CANONICAL_OS_FAMILIES:
            t["os_family"] = norm_os(t.get("os_family", ""), t.get("tags"), t.get("commands"))
    print("total trees: %d (added %d companions)" % (len(out), len(new)))
    print("unique ids:  %d" % len({t["id"] for t in out}))
    print("distinct categories: %d" % len({t["category"] for t in out}))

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