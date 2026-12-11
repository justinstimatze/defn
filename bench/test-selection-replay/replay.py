#!/usr/bin/env python3
"""Offline replay of defn's test selection on real bug fixes. No model calls.

For each head-to-head task (Multi-SWE-bench Go): check out the base commit,
index it with defn, apply the gold fix uncommitted, and ask `defn tests --json`
which tests reach the change -- exactly what the PostToolUse hook computes
after an agent's edit.

Gold = the tests the fix makes pass (fixed_tests entries whose status is not
PASS before the fix and PASS after), top-level names only. Only gold tests that
already exist at the base commit can be credited (an agent could have been
pointed at them); tests the fix PR adds are reported as gold_new.

Baseline = what an agent does without defn: run every test in the packages
of the files it changed. Reported for comparison: recall and how many tests
that run executes.

Usage: replay.py DATASET_DIR WORK_DIR OUT.jsonl [instance_id ...]
"""

import ast
import json
import os
import re
import shutil
import subprocess
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
TASKS = os.path.join(HERE, "..", "head-to-head-go", "tasks.jsonl")
DEFN = os.environ.get("DEFN_BIN", "defn")


def sh(args, cwd, timeout=900, check=True, env=None):
    r = subprocess.run(
        args, cwd=cwd, capture_output=True, text=True, timeout=timeout, env=env
    )
    if check and r.returncode != 0:
        raise RuntimeError(f"{' '.join(args[:3])}: {r.stderr[-800:]}")
    return r.stdout


def gold_tests(rec):
    fixed = rec.get("fixed_tests") or {}
    if isinstance(fixed, str):
        fixed = ast.literal_eval(fixed)
    gold = set()
    for name, st in fixed.items():
        if st.get("fix") == "PASS" and st.get("test") != "PASS":
            gold.add(name.split("/")[0])
    return gold


def test_funcs_by_dir(repo):
    """dir -> set of top-level Test* names, from *_test.go files."""
    out = sh(
        ["git", "grep", "-n", "-E", r"^func (Test[A-Za-z0-9_]*)\(", "--", "*_test.go"],
        repo,
        check=False,
    )
    by_dir = {}
    for line in out.splitlines():
        path, _, rest = line.split(":", 2)
        m = re.match(r"func (Test[A-Za-z0-9_]*)\(", rest)
        if not m or m.group(1) == "TestMain":
            continue
        by_dir.setdefault(os.path.dirname(path) or ".", set()).add(m.group(1))
    return by_dir


def ensure_mirror(work, org, repo):
    mirror = os.path.join(work, "mirrors", f"{org}__{repo}.git")
    if not os.path.isdir(mirror):
        os.makedirs(os.path.dirname(mirror), exist_ok=True)
        sh(
            [
                "git",
                "clone",
                "--bare",
                "--filter=blob:none",
                f"https://github.com/{org}/{repo}.git",
                mirror,
            ],
            work,
            timeout=1800,
        )
    return mirror


def apply_patch(repo, patch, name):
    p = os.path.join(repo, "..", name + ".patch")
    with open(p, "w") as f:
        f.write(patch)
    sh(["git", "apply", "--whitespace=nowarn", os.path.abspath(p)], repo)


def replay(rec, task, work):
    iid = rec["instance_id"]
    mirror = ensure_mirror(work, rec["org"], rec["repo"])
    wt = os.path.join(work, "wt", iid)
    if os.path.isdir(wt):
        sh(["git", "worktree", "remove", "--force", wt], mirror, check=False)
        shutil.rmtree(wt, ignore_errors=True)
    os.makedirs(os.path.dirname(wt), exist_ok=True)
    sh(
        ["git", "worktree", "add", "--detach", wt, task["base_commit_sha"]],
        mirror,
        timeout=1800,
    )

    base_tests = test_funcs_by_dir(wt)
    base_names = set().union(*base_tests.values()) if base_tests else set()

    # Index the base commit as an agent's session would see it. The task's
    # test patch is NOT applied: its new tests usually call functions only
    # the fix adds, so the package would not type-check at index time.
    all_tests = base_tests
    gold = gold_tests(rec)
    where = {}
    for d, names in all_tests.items():
        for n in names:
            where.setdefault(n, set()).add(d)

    t0 = time.time()
    sh([DEFN, "ingest", ".", "--reindex"], wt, timeout=1800)
    ingest_s = time.time() - t0

    apply_patch(wt, rec["fix_patch"], iid + ".fix")
    changed = sh(["git", "diff", "--name-only", "HEAD", "--", "*.go"], wt).split()
    t0 = time.time()
    sel = json.loads(sh([DEFN, "tests", "--json"], wt))
    select_s = time.time() - t0
    by_pkg = sel.get("tests_by_package") or {}
    selected = set(n for names in by_pkg.values() for n in names)

    changed_dirs = set(
        os.path.dirname(p) or "." for p in changed if not p.endswith("_test.go")
    )
    naive = set()
    for d in changed_dirs:
        naive |= all_tests.get(d, set())

    res = {
        "instance_id": iid,
        "changed_files": changed,
        "gold": sorted(gold),
        "gold_preexisting": sorted(g for g in gold if g in base_names),
        "gold_new": sorted(g for g in gold if g not in base_names),
        "gold_dirs": {g: sorted(where.get(g, [])) for g in gold},
        "defn_selected_count": len(selected),
        "defn_selected_pkgs": len(by_pkg),
        "defn_hits": sorted(gold & selected),
        "defn_commands": sel.get("Commands"),
        "touched_defs": sel.get("touched"),
        "dispatch_callers": sel.get("dispatch_callers"),
        "naive_count": len(naive),
        "naive_hits": sorted(gold & naive),
        "ingest_s": round(ingest_s, 1),
        "select_s": round(select_s, 2),
    }
    sh(["git", "worktree", "remove", "--force", wt], mirror, check=False)
    shutil.rmtree(wt, ignore_errors=True)
    return res


def main():
    dataset_dir, work, out = sys.argv[1:4]
    only = set(sys.argv[4:])
    recs = {}
    for fn in os.listdir(dataset_dir):
        if fn.endswith(".jsonl"):
            with open(os.path.join(dataset_dir, fn)) as f:
                for line in f:
                    r = json.loads(line)
                    recs[r["instance_id"]] = r
    tasks = [json.loads(l) for l in open(TASKS)]
    done = set()
    if os.path.exists(out):
        done = {json.loads(l)["instance_id"] for l in open(out)}
    for task in tasks:
        iid = task["instance_id"]
        if (only and iid not in only) or iid in done:
            continue
        rec = recs.get(iid)
        if rec is None:
            res = {"instance_id": iid, "error": "not in dataset"}
        else:
            try:
                res = replay(rec, task, work)
            except Exception as e:  # record and move on
                res = {"instance_id": iid, "error": str(e)[-1500:]}
        with open(out, "a") as f:
            f.write(json.dumps(res) + "\n")
        print(
            iid,
            "error"
            if "error" in res
            else f"gold={len(res['gold'])} defn={len(res['defn_hits'])}/{res['defn_selected_count']} "
            f"naive={len(res['naive_hits'])}/{res['naive_count']}",
            flush=True,
        )


if __name__ == "__main__":
    main()
