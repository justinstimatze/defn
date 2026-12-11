#!/usr/bin/env python3
"""Summarize crosspkg.py output files."""
import json, sys, statistics
rows = [json.loads(l) for f in sys.argv[1:] for l in open(f)]
rows = [r for r in rows if "skipped" not in r]
killed = [r for r in rows if r["gold_own"] or r["gold_other"]]
cross = [r for r in killed if r["gold_other"]]
print(f"mutations: {len(rows)}, caught by some test: {len(killed)}, with failures in OTHER packages: {len(cross)}")
for sel in ("pkg", "callers", "defn"):
    rec = []
    full = 0
    for r in killed:
        g = set(r["gold_own"]) | set(r["gold_other"])
        h = set(r["hits"][sel]) & g
        rec.append(len(h) / len(g)); full += len(h) == len(g)
    caught = sum(1 for r in killed if set(r["hits"][sel]))
    cost = statistics.median(r["sel_counts"][sel] for r in rows)
    print(f"  {sel:8} detects the break in {caught}/{len(killed)}; finds every failing test in {full}/{len(killed)}; mean recall {statistics.mean(rec):.2f}; median tests run {cost}")
print(f"  all-dependents (ground truth) median tests run {statistics.median(r['sel_counts']['all_dependents'] for r in rows)}")
diff = [(r["def"], len(set(r["hits"]["defn"]) - set(r["hits"]["callers"])), len(set(r["hits"]["callers"]) - set(r["hits"]["defn"]))) for r in killed]
print("  defn-only hits vs callers rule:", [d for d in diff if d[1]], " callers-only:", [d for d in diff if d[2]])
