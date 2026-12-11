#!/usr/bin/env python3
"""Summarize replay.py output: does defn's selection name the tests a fix
needed, and at what selection size, against the run-the-changed-packages
baseline. Usage: summarize.py replay.jsonl"""

import json
import re
import statistics
import sys

HOOK_BUDGET = 800  # bytes of hook note, as in cmd/defn tests --hook


def hook_visible(cmds):
    """Tests named in the command lines that fit the hook's byte budget
    (approximate: HookContext keeps whole lines in order)."""
    seen, used = set(), 0
    for c in cmds or []:
        if used + len(c) + 1 > HOOK_BUDGET:
            break
        used += len(c) + 1
        m = re.search(r"-run '\^\((.*)\)\$'", c)
        if m:
            seen |= set(m.group(1).split("|"))
        else:
            seen.add("*pkg:" + c.split()[2])
    return seen


rows = [json.loads(l) for l in open(sys.argv[1])]

# Optional DATASET_DIR: derive "edited gold" -- pre-existing gold tests the
# fix PR's test patch edits (named in a hunk header). Fixed_tests alone is
# inflated: when the test patch adds a test calling a not-yet-written
# function, the whole package fails to compile before the fix, so every
# test in it counts as "fixed" -- a set that favors run-the-package by
# construction. Edited gold is the tests the PR author changed to check
# the behavior.
if len(sys.argv) > 2:
    import os
    patches = {}
    for fn in os.listdir(sys.argv[2]):
        if fn.endswith(".jsonl"):
            for line in open(os.path.join(sys.argv[2], fn)):
                r = json.loads(line)
                patches[r["instance_id"]] = r["test_patch"]
    for r in rows:
        tp = patches.get(r["instance_id"], "")
        # A hunk header names the function BEFORE the hunk, so a pure
        # addition after TestX would wrongly credit TestX. Count a header
        # test as edited only when its hunk also removes lines.
        edited = set()
        for hunk in re.split(r"(?m)^(?=@@ )", tp):
            m = re.match(r"@@[^@]*@@ func (Test[A-Za-z0-9_]*)\(", hunk)
            if m and re.search(r"(?m)^-(?!--)", hunk):
                edited.add(m.group(1))
        r["gold_edited"] = sorted(set(r.get("gold_preexisting", [])) & edited)
ok = [r for r in rows if "error" not in r]
err = [r for r in rows if "error" in r]
print(f"tasks: {len(rows)} replayed, {len(err)} errors")
for r in err:
    print(f"  ERROR {r['instance_id']}: {r['error'][-200:]!r}")

pre = [r for r in ok if r["gold_preexisting"]]
print(
    f"\ntasks whose fix is judged by tests that already existed: {len(pre)}/{len(ok)}"
)
print(
    f"tasks judged only by tests the fix PR added: {sum(1 for r in ok if not r['gold_preexisting'])}"
)


def recall(r, hits_key, gold_key):
    g = set(r[gold_key])
    return len(g & set(r[hits_key])) / len(g) if g else None


print(
    "\n{:<28} {:>5} {:>13} {:>13} {:>8} {:>8}".format(
        "task", "gold", "defn hit/sel", "naive hit/sel", "hookvis", "pkgs"
    )
)
for r in ok:
    g = set(r["gold_preexisting"])
    vis = hook_visible(r["defn_commands"])
    gdirs = r["gold_dirs"]
    vis_hits = sum(
        1
        for t in g
        if t in vis
        or any(
            ("*pkg:./" + d) in vis or ("*pkg:." if d == "." else "") in vis
            for d in gdirs.get(t, [])
        )
    )
    r["_hookvis"] = vis_hits
    print(
        "{:<28} {:>5} {:>13} {:>13} {:>8} {:>8}".format(
            r["instance_id"],
            len(g),
            f"{len(g & set(r['defn_hits']))}/{r['defn_selected_count']}",
            f"{len(g & set(r['naive_hits']))}/{r['naive_count']}",
            vis_hits,
            r["defn_selected_pkgs"],
        )
    )


def agg(name, key, rs):
    vals = [recall(r, key, "gold_preexisting") for r in rs]
    vals = [v for v in vals if v is not None]
    full = sum(1 for v in vals if v == 1.0)
    print(
        f"  {name}: mean recall {statistics.mean(vals):.2f}, all gold found in {full}/{len(vals)} tasks"
    )


print("\nOver pre-existing gold tests:")
agg("defn", "defn_hits", pre)
agg("naive (changed pkgs)", "naive_hits", pre)
hv = [r["_hookvis"] / len(r["gold_preexisting"]) for r in pre]
print(f"  defn hook note (800 B): mean recall {statistics.mean(hv):.2f}")
only_defn = [
    r["instance_id"]
    for r in pre
    if set(r["gold_preexisting"]) & set(r["defn_hits"]) - set(r["naive_hits"])
]
only_naive = [
    r["instance_id"]
    for r in pre
    if set(r["gold_preexisting"]) & set(r["naive_hits"]) - set(r["defn_hits"])
]
print(f"  gold found by defn but not naive: {len(only_defn)} tasks {only_defn}")
print(f"  gold found by naive but not defn: {len(only_naive)} tasks {only_naive}")
print(
    "\nSelection size (tests): defn median {}, naive median {}".format(
        statistics.median(r["defn_selected_count"] for r in ok),
        statistics.median(r["naive_count"] for r in ok),
    )
)
print("Gold over all (incl. new tests, indexed after the test patch):")
agg("defn", "defn_hits", [dict(r, gold_preexisting=r["gold"]) for r in ok if r["gold"]])
agg(
    "naive",
    "naive_hits",
    [dict(r, gold_preexisting=r["gold"]) for r in ok if r["gold"]],
)
print(
    "ingest s median {}, select s median {}".format(
        statistics.median(r["ingest_s"] for r in ok),
        statistics.median(r["select_s"] for r in ok),
    )
)

if len(sys.argv) > 2:
    ed = [r for r in ok if r.get("gold_edited")]
    print(f"\nEdited gold (pre-existing tests the PR's test patch edits): {len(ed)} tasks")
    agg("defn", "defn_hits", [dict(r, gold_preexisting=r["gold_edited"]) for r in ed])
    agg("naive", "naive_hits", [dict(r, gold_preexisting=r["gold_edited"]) for r in ed])
    for r in ed:
        g = set(r["gold_edited"])
        print(f"  {r['instance_id']:<28} edited {len(g)}: defn {len(g & set(r['defn_hits']))}/{r['defn_selected_count']}  naive {len(g & set(r['naive_hits']))}/{r['naive_count']}")
