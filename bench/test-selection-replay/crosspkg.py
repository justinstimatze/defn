#!/usr/bin/env python3
"""Cross-package break test. No model calls.

Question: when a change breaks tests in OTHER packages, does defn's
reference-graph test selection catch them better than cheap rules?

For a repo at a fixed commit: pick functions/methods that have callers in
another package, inject one behavior-changing edit that still compiles
(flip a comparison or a returned bool), and run the tests of every package
that depends on the changed one. Tests that fail (and passed at baseline)
are the ground truth. Then score three selectors:

  pkg      tests in the changed file's package (what agents usually run)
  callers  pkg + every package holding a reference to the def, found with
           gopls references (an agent with gopls could do this)
  defn     `defn tests --json` (transitive reach over defn's graph)

Cost of a selector = number of tests it would run.

Usage: crosspkg.py REPO_DIR OUT.jsonl N_MUTATIONS [SEED]
REPO_DIR must be a git checkout already indexed by `defn ingest . --reindex`.
"""

import json
import os
import random
import re
import sqlite3
import subprocess
import sys
import time

DEFN = os.environ.get("DEFN_BIN", "defn")
GOFLAGS_P = os.environ.get("CROSSPKG_P", "3")
NICE = ["nice", "-n", "19"]


def sh(args, cwd, timeout=900, check=True):
    r = subprocess.run(args, cwd=cwd, capture_output=True, text=True, timeout=timeout)
    if check and r.returncode != 0:
        raise RuntimeError(f"{' '.join(args[:4])}: {r.stderr[-600:]}")
    return r.stdout


def module_path(repo):
    return sh(["go", "list", "-m"], repo).strip().splitlines()[0]


def pkg_graph(repo):
    """import path -> dir, and import path -> set of packages whose test
    binaries (transitively) depend on it."""
    out = sh(
        [
            "go",
            "list",
            "-test",
            "-f",
            '{{.ImportPath}}|{{.Dir}}|{{join .Deps ","}}',
            "./...",
        ],
        repo,
        timeout=1800,
    )
    dirs, rdeps = {}, {}
    for line in out.splitlines():
        ip, d, deps = line.split("|", 2)
        if ip.endswith(".test"):
            owner = ip[: -len(".test")]
            for dep in deps.split(","):
                dep = dep.split(" [")[0]
                rdeps.setdefault(dep, set()).add(owner)
            rdeps.setdefault(owner, set()).add(owner)
        elif " [" not in ip:
            dirs[ip] = d
    return dirs, rdeps


def tests_in_dir(repo, rel):
    out = sh(
        [
            "git",
            "grep",
            "-h",
            "-E",
            r"^func (Test[A-Za-z0-9_]*)\(",
            "--",
            f"{rel}/*_test.go",
        ],
        repo,
        check=False,
    )
    names = set()
    for line in out.splitlines():
        m = re.match(r"func (Test[A-Za-z0-9_]*)\(", line)
        # git grep pathspec "dir/*_test.go" also matches subdirs; filter below
        if m and m.group(1) != "TestMain":
            names.add(m.group(1))
    return names


def tests_by_dir(repo):
    out = sh(
        ["git", "grep", "-n", "-E", r"^func (Test[A-Za-z0-9_]*)\(", "--", "*_test.go"],
        repo,
        check=False,
    )
    by = {}
    for line in out.splitlines():
        path, _, rest = line.split(":", 2)
        m = re.match(r"func (Test[A-Za-z0-9_]*)\(", rest)
        if m and m.group(1) != "TestMain":
            by.setdefault(os.path.dirname(path) or ".", set()).add(m.group(1))
    return by


def run_tests(repo, pkgs, timeout=900):
    """{(pkgImportPath, TopLevelTest): 'pass'|'fail'} plus build-failed pkgs."""
    if not pkgs:
        return {}, set()
    args = (
        NICE
        + ["go", "test", "-count=1", "-json", "-p", GOFLAGS_P, "-timeout", "300s"]
        + sorted(pkgs)
    )
    try:
        r = subprocess.run(
            args, cwd=repo, capture_output=True, text=True, timeout=timeout
        )
        out = r.stdout
    except subprocess.TimeoutExpired as e:
        out = (
            (e.stdout or b"").decode()
            if isinstance(e.stdout, bytes)
            else (e.stdout or "")
        )
    res, broken = {}, set()
    for line in out.splitlines():
        try:
            ev = json.loads(line)
        except ValueError:
            continue
        if (
            ev.get("Action") in ("pass", "fail")
            and ev.get("Test")
            and "/" not in ev["Test"]
        ):
            res[(ev["Package"], ev["Test"])] = ev["Action"]
        elif ev.get("Action") == "fail" and not ev.get("Test"):
            broken.add(ev.get("Package"))
    return res, broken


FLIPS = [
    (" == ", " != "),
    (" != ", " == "),
    (" < ", " >= "),
    (" > ", " <= "),
    (" <= ", " > "),
    (" >= ", " < "),
    (" && ", " || "),
    (" || ", " && "),
    ("return true", "return false"),
    ("return false", "return true"),
]


def outside_strings(line, idx):
    return line[:idx].count('"') % 2 == 0 and line[:idx].count("`") % 2 == 0


def mutate(lines, start, end, rng):
    """Flip one operator inside lines[start..end] (1-based, body after the
    signature line). Returns (lineno, old, new) or None."""
    cands = []
    for ln in range(start + 1, end):
        text = lines[ln - 1]
        s = text.strip()
        if s.startswith("//"):
            continue
        for a, b in FLIPS:
            i = text.find(a)
            if i >= 0 and outside_strings(text, i):
                cands.append((ln, a, b))
    if not cands:
        return None
    ln, a, b = rng.choice(cands)
    old = lines[ln - 1]
    lines[ln - 1] = old.replace(a, b, 1)
    return ln, old, lines[ln - 1]


def gopls_ref_dirs(repo, rel, line, name):
    all_lines = open(os.path.join(repo, rel)).read().splitlines()
    # start_line may point at the doc comment; find the func line itself.
    while line <= len(all_lines) and not all_lines[line - 1].startswith("func "):
        line += 1
    if line > len(all_lines):
        return None
    text = all_lines[line - 1]
    col = text.find(name + "(")
    if col < 0:
        col = text.find(name)
    if col < 0:
        return None
    out = sh(
        NICE + ["gopls", "references", f"{rel}:{line}:{col + 1}"],
        repo,
        timeout=600,
        check=False,
    )
    dirs = set()
    for l in out.splitlines():
        p = l.split(":")[0]
        if p.startswith(repo):
            p = os.path.relpath(p, repo)
        dirs.add(os.path.dirname(p) or ".")
    return dirs


def main():
    repo, out_path, n = sys.argv[1], sys.argv[2], int(sys.argv[3])
    seed = int(sys.argv[4]) if len(sys.argv) > 4 else 1
    rng = random.Random(seed)
    repo = os.path.abspath(repo)
    mod = module_path(repo)
    dirs, rdeps = pkg_graph(repo)
    dir_to_ip = {os.path.relpath(d, repo): ip for ip, d in dirs.items()}
    by_dir = tests_by_dir(repo)

    base_path = os.path.join(
        os.path.dirname(out_path), os.path.basename(repo) + ".baseline.json"
    )
    if os.path.exists(base_path):
        baseline = {
            tuple(k.split("|")): v for k, v in json.load(open(base_path)).items()
        }
    else:
        t0 = time.time()
        baseline, _ = run_tests(repo, ["./..."], timeout=3600)
        json.dump({"|".join(k): v for k, v in baseline.items()}, open(base_path, "w"))
        print(f"baseline: {len(baseline)} tests in {time.time() - t0:.0f}s", flush=True)

    db = sqlite3.connect(os.path.join(repo, ".defn", "defn.db"))
    rows = db.execute("""
        SELECT d.id, d.name, d.receiver, d.source_file, d.start_line, d.end_line, m.path,
               COUNT(DISTINCT cm.path) AS other_pkgs
        FROM definitions d JOIN modules m ON m.id = d.module_id
        JOIN refs r ON r.to_def = d.id
        JOIN definitions c ON c.id = r.from_def JOIN modules cm ON cm.id = c.module_id
        WHERE d.kind IN ('function','method') AND d.test = 0
          AND d.end_line - d.start_line BETWEEN 3 AND 80
          AND d.source_file NOT LIKE '%_test.go'
          AND cm.path != m.path AND cm.path NOT LIKE m.path || '_test'
        GROUP BY d.id HAVING other_pkgs >= 1""").fetchall()
    rng.shuffle(rows)
    print(f"candidates with cross-package callers: {len(rows)}", flush=True)

    done = 0
    with open(out_path, "a") as out:
        for did, name, recv, rel, start, end, pkg_ip, other_pkgs in rows:
            if done >= n:
                break
            path = os.path.join(repo, rel)
            src = open(path).read()
            lines = src.split("\n")
            m = mutate(lines, start, end, rng)
            if not m:
                continue
            open(path, "w").write("\n".join(lines))
            try:
                pkg_dir = os.path.dirname(rel) or "."
                ip = dir_to_ip.get(pkg_dir)
                if (
                    ip is None
                    or subprocess.run(
                        ["go", "build", "./" + pkg_dir], cwd=repo, capture_output=True
                    ).returncode
                    != 0
                ):
                    continue
                dependents = sorted(rdeps.get(ip, {ip}))
                if len(dependents) > int(os.environ.get("CROSSPKG_MAXDEPS", "80")):
                    rec = {
                        "def": f"{recv or ''}.{name}",
                        "skipped": f"{len(dependents)} dependent packages",
                    }
                    out.write(json.dumps(rec) + "\n")
                    out.flush()
                    continue
                t0 = time.time()
                results, broken = run_tests(repo, dependents)
                gold = sorted(
                    f"{p}|{t}"
                    for (p, t), v in results.items()
                    if v == "fail" and baseline.get((p, t)) == "pass"
                )
                sel = json.loads(sh([DEFN, "tests", "--json"], repo))
                defn_sel = {
                    f"{dir_to_ip.get(d, d)}|{t}"
                    for d, ts in (sel.get("tests_by_package") or {}).items()
                    for t in ts
                }
                ref_dirs = gopls_ref_dirs(repo, rel, start, name) or set()
                ref_dirs.add(pkg_dir)

                def rule(dset):
                    return {
                        f"{dir_to_ip.get(d, d)}|{t}"
                        for d in dset
                        for t in by_dir.get(d, ())
                    }

                pkg_sel = rule({pkg_dir})
                callers_sel = rule(ref_dirs)
                own = [g for g in gold if g.split("|")[0] == ip]
                other = [g for g in gold if g.split("|")[0] != ip]
                rec = {
                    "def": f"{recv + '.' if recv else ''}{name}",
                    "file": rel,
                    "pkg": ip,
                    "mutation": [m[0], m[1].strip(), m[2].strip()],
                    "dependent_pkgs": len(dependents),
                    "callers_other_pkgs": other_pkgs,
                    "gold_own": own,
                    "gold_other": other,
                    "broken_pkgs": sorted(broken),
                    "sel_counts": {
                        "pkg": len(pkg_sel),
                        "callers": len(callers_sel),
                        "defn": len(defn_sel),
                        "all_dependents": sum(
                            1 for k, v in baseline.items() if k[0] in dependents
                        ),
                    },
                    "hits": {
                        "pkg": sorted(set(gold) & pkg_sel),
                        "callers": sorted(set(gold) & callers_sel),
                        "defn": sorted(set(gold) & defn_sel),
                    },
                    "test_s": round(time.time() - t0),
                }
                out.write(json.dumps(rec) + "\n")
                out.flush()
                done += 1
                print(
                    f"{rec['def']}: gold own={len(own)} other={len(other)} | "
                    f"pkg {len(rec['hits']['pkg'])}/{len(pkg_sel)} callers {len(rec['hits']['callers'])}/{len(callers_sel)} "
                    f"defn {len(rec['hits']['defn'])}/{len(defn_sel)} ({rec['test_s']}s)",
                    flush=True,
                )
            finally:
                open(path, "w").write(src)


if __name__ == "__main__":
    main()
