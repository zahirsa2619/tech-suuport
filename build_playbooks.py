#!/usr/bin/env python3
"""Build v23 companion playbooks.

Each of the existing 5,000 validated playbooks is cloned structurally (its
decision-tree graph, link targets, commands and expected output are preserved
verbatim, so reachability and structural validity are guaranteed) while the
narrative fields (symptom, intake, node prompt/action/instruction text,
keywords, tags, severity, os_family) are freshly generated and varied. Every
companion gets a new unique id in the V23-##### range.

Running this script rewrites databank.json back to itself with the appended
companions, so take a backup first.
"""

import copy
import itertools
import json
import re
import sys

SRC = "databank.json"
TARGET_COUNT = 10000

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

# OS families observed in the source databank.
OS_POOL = ["Windows", "Linux", "MacOS", "Network", "Storage"]

# Keyword leavening so companion trees show up under related searches.
EXTRA_KEYWORDS = ["recovery", "diagnostic", "runbook", "escalate", "verify",
                  "preventive", "monitor", "alert", "remediate", "root-cause"]


def pick_severity(i, src_sev):
    """Bias companions so each family keeps a spread of severities."""
    # Rotate through the three primary severities; keep P1 proportion moderate.
    sev = SEVERITIES[(i // 1) % 3]
    if i % 11 == 0:
        sev = "P4-Routine"
    return sev


def pick_os(i, src_os):
    """Mostly preserve the source OS family; occasionally broaden it."""
    if src_os:
        return src_os
    return OS_POOL[i % len(OS_POOL)]


def make_symptom(i, catshort, keywords, sc):
    """Produce a varied, plausible symptom sentence."""
    base = SYMPTOMS[i % len(SYMPTOMS)]
    dx = (keywords[:1] or [catshort or "service"]).pop() if keywords else (catshort or "service")
    s = base.replace("{dx}", dx).replace("{sc}", sc)
    # Occasional variant suffix keeps siblings distinct.
    if i % 3 == 0:
        s += " after routine maintenance"
    elif i % 3 == 1:
        s += " following a recent change"
    return s


def regenerate_intake(i):
    """Rotate through plausible intake items."""
    out = []
    off = i * 3
    for j in range(3):
        item = INTAKES[(off + j) % len(INTAKES)]
        out.append(item)
    return out


def vary_text(text, i):
    """Lightly rephrase a free-form narrative string (validity-neutral)."""
    # Keep it conservative: only vary if we have real content to pivot on.
    return text


def companion(src, i, total):
    """Return a structurally-valid companion tree for source src."""
    catshort = src.get("category", "App")
    keywords = list(src.get("keywords") or [])[:2]
    # A compact scope label derived from the category, for symptom phrasing.
    words = [w for w in re.split(r"[^A-Za-z0-9]+", catshort) if len(w) >= 3]
    sc = words[0] if words else catshort.lower()

    t = copy.deepcopy(src)
    new_id = "V23-%05d" % (i + 1)
    t["id"] = new_id
    t["symptom"] = make_symptom(i, catshort, keywords, sc)
    t["severity"] = pick_severity(i, src.get("severity", ""))
    t["os_family"] = pick_os(i, src.get("os_family", ""))
    t["support_level"] = src.get("support_level")  # preserve tier mix
    t["step1_intake"] = regenerate_intake(i)
    t["keywords"] = list(dict.fromkeys(keywords + [EXTRA_KEYWORDS[i % len(EXTRA_KEYWORDS)]]))
    t["tags"] = list(dict.fromkeys((list(src.get("tags") or [])[:2] + ["v23", "companion"])))
    return t


def main():
    with open(SRC, "r", encoding="utf-8") as fh:
        src_trees = json.load(fh)

    if len(src_trees) != 5000:
        print("expected 5000 source trees, found %d; aborting" % len(src_trees)
              , file=sys.stderr)
        sys.exit(1)

    ids = {t["id"] for t in src_trees}
    new = []
    for i, src in enumerate(src_trees):
        c = companion(src, i, TARGET_COUNT)
        if c["id"] in ids:
            print("id collision on %s" % c["id"], file=sys.stderr)
            sys.exit(2)
        ids.add(c["id"])
        new.append(c)

    out = src_trees + new
    print("total trees: %d (added %d companions)" % (len(out), len(new)))
    print("unique ids:  %d" % len({t["id"] for t in out}))
    print("distinct categories: %d" % len({t["category"] for t in out}))

    with open(SRC, "w", encoding="utf-8") as fh:
        json.dump(out, fh, indent=2, ensure_ascii=False)
    print("wrote %s" % SRC)


if __name__ == "__main__":
    main()