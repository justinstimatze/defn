#!/usr/bin/env python3
"""Did past agent sessions ship regressions, and would a post-edit test
check have caught them? No model calls.

For each recorded benchmark session (prometheus / etcd corpora, both arms):
rebuild the agent's patch by replaying its Edit/Write/MultiEdit calls onto
the task's base commit (edits made through Bash -- sed, heredocs -- are not
replayed; counted as `bash_writes`). Then, over every package whose tests
depend on a package the agent changed:

  base    tests at the base commit
  gold    tests with the official fix applied (non-test files only)
  agent   tests with the agent's patch applied

A regression is a test that passes at base AND with the gold fix but fails
with the agent's patch: something the agent broke that the intended change
does not. For each regression, record which selector would have run it:

  pkg     every test in the packages of the Go files the agent changed
  hybrid  pkg plus `defn tests` (graph reach; defn indexes the base commit)

All runs use -short and nice. Usage:
  agent_regress.py MIRROR.git TASKS.jsonl OUT.jsonl ARM_DIR [ARM_DIR...]
"""

import json
import os
import re
import shutil
import subprocess
import sys
import time

DEFN = os.environ.get("DEFN_BIN", "defn")
WORK = os.path.expanduser("~/.cache/defn-replay/agent")
NICE = ["nice", "-n", "19"]


def sh(args, cwd, timeout=1800, check=True, stdin=None):
    r = subprocess.run(
        args, cwd=cwd, capture_output=True, text=True, timeout=timeout, input=stdin
    )
    if check and r.returncode != 0:
        raise RuntimeError(f"{' '.join(args[:4])}: {r.stderr[-600:]}")
    return r.stdout


def edits_of(run):
    """Ordered (tool, args) for file-writing tool calls, plus a count of
    Bash calls that look like they write files."""
    out, bash_writes = [], 0
    for msg in run.get("fncall_messages") or []:
        if not isinstance(msg, dict):
            continue
        for tc in msg.get("tool_calls") or []:
            f = tc.get("function", {})
            name = f.get("name")
            try:
                args = json.loads(f.get("arguments") or "{}")
            except ValueError:
                continue
            if name in ("Edit", "Write", "MultiEdit"):
                out.append((name, args))
            elif name == "Bash" and re.search(
                r"sed -i|> *\S+\.go|cat *>|tee ", args.get("command", "")
            ):
                bash_writes += 1
    return out, bash_writes


def rel_path(p):
    m = re.search(r"__(?:files|defn)/(.+)$", p)
    return m.group(1) if m else None


def replay(repo, edits):
    applied = failed = 0
    for name, a in edits:
        rel = rel_path(a.get("file_path", ""))
        if not rel:
            failed += 1
            continue
        root = os.path.realpath(repo)
        path = os.path.realpath(os.path.join(root, rel))
        if os.path.commonpath([root, path]) != root or "/.git/" in path + "/":
            failed += 1
            continue
        if name == "Write":
            os.makedirs(os.path.dirname(path), exist_ok=True)
            open(path, "w").write(a.get("content", ""))
            applied += 1
            continue
        if not os.path.exists(path):
            failed += 1
            continue
        text = open(path).read()
        pairs = a.get("edits") if name == "MultiEdit" else [a]
        ok = True
        for e in pairs:
            old, new = e.get("old_string", ""), e.get("new_string", "")
            if old not in text:
                ok = False
                break
            text = (
                text.replace(old, new)
                if e.get("replace_all")
                else text.replace(old, new, 1)
            )
        if ok:
            open(path, "w").write(text)
            applied += 1
        else:
            failed += 1
    return applied, failed


def changed_go(repo):
    out = sh(["git", "status", "--porcelain", "--untracked-files=all"], repo)
    return sorted(
        {l[3:].strip() for l in out.splitlines() if l[3:].strip().endswith(".go")}
    )


PKG_MOD = {}  # import path -> module dir (relative to the repo root)


def module_dirs(repo):
    """Every Go module in the repo (etcd and others keep several), skipping
    testdata and vendor copies."""
    out = sh(["git", "ls-files", "go.mod", "*/go.mod"], repo)
    mods = [os.path.dirname(m) or "." for m in out.split()
            if "testdata/" not in m and "vendor/" not in m]
    return sorted(mods) or ["."]


def pkg_graph(repo):
    dirs, rdeps = {}, {}
    PKG_MOD.clear()
    for mod in module_dirs(repo):
        out = sh(
            NICE + ["go", "list", "-e", "-test", "-f",
                    '{{.ImportPath}}|{{.Dir}}|{{join .Deps ","}}', "./..."],
            os.path.join(repo, mod), check=False,
        )
        for line in out.splitlines():
            parts = line.split("|", 2)
            if len(parts) != 3:
                continue
            ip, d, deps = parts
            if ip.endswith(".test"):
                owner = ip[: -len(".test")]
                for dep in deps.split(","):
                    rdeps.setdefault(dep.split(" [")[0], set()).add(owner)
                rdeps.setdefault(owner, set()).add(owner)
            elif " [" not in ip and d:
                dirs[ip] = os.path.relpath(d, repo)
                PKG_MOD[ip] = mod
    return dirs, rdeps


def run_tests(repo, pkgs):
    """Run pkgs' tests, one `go test` per module (a package can only be
    tested from inside its own module)."""
    by_mod = {}
    for p in pkgs:
        if p in PKG_MOD:
            by_mod.setdefault(PKG_MOD[p], []).append(p)
    res = {}
    for mod, ps in sorted(by_mod.items()):
        args = NICE + ["go", "test", "-short", "-count=1", "-json", "-p", "1",
                       "-timeout", "600s"] + sorted(ps)
        try:
            out = subprocess.run(args, cwd=os.path.join(repo, mod), capture_output=True,
                                 text=True, timeout=3600).stdout
        except subprocess.TimeoutExpired as e:
            out = e.stdout.decode() if isinstance(e.stdout, bytes) else (e.stdout or "")
        for line in out.splitlines():
            try:
                ev = json.loads(line)
            except ValueError:
                continue
            if ev.get("Action") in ("pass", "fail") and ev.get("Test") and "/" not in ev["Test"]:
                res[f"{ev['Package']}|{ev['Test']}"] = ev["Action"]
    return res


def tests_in_dirs(repo, dirs, dir_to_ip):
    sel = set()
    for d in dirs:
        out = sh(
            [
                "git",
                "grep",
                "-h",
                "-E",
                r"^func (Test[A-Za-z0-9_]*)\(",
                "--",
                f"{d}/*_test.go",
            ],
            repo,
            check=False,
        )
        for line in out.splitlines():
            m = re.match(r"func (Test[A-Za-z0-9_]*)\(", line)
            if m and m.group(1) != "TestMain":
                sel.add(f"{dir_to_ip.get(d, d)}|{m.group(1)}")
    return sel


def main():
    mirror, tasks_path, out_path, arm_dirs = (
        sys.argv[1],
        sys.argv[2],
        sys.argv[3],
        sys.argv[4:],
    )
    tasks = {json.loads(l)["instance_id"]: json.loads(l) for l in open(tasks_path)}
    done = set()
    if os.path.exists(out_path):
        done = {
            (json.loads(l)["arm"], json.loads(l)["instance_id"]) for l in open(out_path)
        }
    by_task = {}
    for arm in arm_dirs:
        for fn in sorted(os.listdir(arm)):
            if fn.endswith(".json"):
                iid = fn[:-5]
                if (arm, iid) not in done and iid in tasks:
                    by_task.setdefault(iid, []).append(
                        (arm, json.load(open(os.path.join(arm, fn))))
                    )
    os.makedirs(WORK, exist_ok=True)
    for iid, runs in by_task.items():
        if shutil.disk_usage(WORK).free < 5e9:
            print("STOPPING: under 5 GB free on disk", flush=True)
            return
        task = tasks[iid]
        wt = os.path.join(WORK, iid)
        # Private build cache per task, wiped afterwards: these test runs
        # compile whole repos and would otherwise fill the shared cache.
        gocache = os.path.join(WORK, "gocache")
        os.environ["GOCACHE"] = gocache
        if os.path.isdir(wt):
            sh(["git", "worktree", "remove", "--force", wt], mirror, check=False)
            shutil.rmtree(wt, ignore_errors=True)
        sh(["git", "worktree", "prune"], mirror, check=False)
        sh(
            ["git", "worktree", "add", "-q", "--detach", wt, task["base_commit_sha"]],
            mirror,
        )
        try:
            dirs, rdeps = pkg_graph(wt)
            dir_to_ip = {d: ip for ip, d in dirs.items()}
            sh([DEFN, "ingest", ".", "--reindex"], wt)
            sh(
                ["git", "checkout", "-q", "--", "."], wt
            )  # ingest must not leave edits behind
            # Rebuild each patch first, to know the union of affected packages.
            patches = []
            for arm, run in runs:
                edits, bash_writes = edits_of(run)
                applied, failed = replay(wt, edits)
                changed = changed_go(wt)
                diff = sh(["git", "diff", "HEAD"], wt) + "".join(
                    sh(["git", "diff", "--no-index", "/dev/null", f], wt, check=False)
                    for f in sh(
                        ["git", "ls-files", "--others", "--exclude-standard"], wt
                    ).split()
                )
                sel = json.loads(sh([DEFN, "tests", "--json"], wt)) if changed else {}
                patches.append(
                    (arm, run, edits, bash_writes, applied, failed, changed, diff, sel)
                )
                sh(["git", "checkout", "-q", "--", "."], wt)
                sh(["git", "clean", "-qfd", "-e", ".defn"], wt)
            affected = set()
            for p in patches:
                for f in p[6]:
                    ip = dir_to_ip.get(os.path.dirname(f) or ".")
                    if ip:
                        affected |= rdeps.get(ip, {ip})
            t0 = time.time()
            base = run_tests(wt, affected)
            sh(
                ["git", "apply", "--exclude=*_test.go", "-"],
                wt,
                stdin=task["fix_patch"],
                check=False,
            )
            gold = run_tests(wt, affected)
            sh(["git", "checkout", "-q", "--", "."], wt)
            sh(["git", "clean", "-qfd", "-e", ".defn"], wt)
            print(
                f"{iid}: {len(affected)} affected pkgs, base/gold runs {time.time() - t0:.0f}s",
                flush=True,
            )
            for (
                arm,
                run,
                edits,
                bash_writes,
                applied,
                failed,
                changed,
                diff,
                sel,
            ) in patches:
                rec = {
                    "arm": arm,
                    "instance_id": iid,
                    "edits": len(edits),
                    "applied": applied,
                    "failed_edits": failed,
                    "bash_writes": bash_writes,
                    "changed_go": changed,
                }
                if changed:
                    if diff.strip():
                        sh(
                            ["git", "apply", "--whitespace=nowarn", "-"],
                            wt,
                            stdin=diff,
                            check=False,
                        )
                    my_pkgs = set()
                    for f in changed:
                        ip = dir_to_ip.get(os.path.dirname(f) or ".")
                        if ip:
                            my_pkgs |= rdeps.get(ip, {ip})
                    after = run_tests(wt, my_pkgs)
                    sh(["git", "checkout", "-q", "--", "."], wt)
                    sh(["git", "clean", "-qfd", "-e", ".defn"], wt)
                    regress = sorted(
                        k
                        for k, v in after.items()
                        if v == "fail"
                        and base.get(k) == "pass"
                        and gold.get(k) == "pass"
                    )
                    pkg_sel = tests_in_dirs(
                        wt, {os.path.dirname(f) or "." for f in changed}, dir_to_ip
                    )
                    defn_sel = {
                        f"{dir_to_ip.get(d, d)}|{t}"
                        for d, ts in (sel.get("tests_by_package") or {}).items()
                        for t in ts
                    }
                    rec.update(
                        {
                            "regressions": regress,
                            "caught_pkg": sorted(set(regress) & pkg_sel),
                            "caught_hybrid": sorted(
                                set(regress) & (pkg_sel | defn_sel)
                            ),
                            "n_pkg": len(pkg_sel),
                            "n_hybrid": len(pkg_sel | defn_sel),
                            "n_dependents": len(
                                [k for k in base if k.split("|")[0] in my_pkgs]
                            ),
                        }
                    )
                with open(out_path, "a") as out:
                    out.write(json.dumps(rec) + "\n")
                print(
                    f"  {os.path.basename(arm)} {iid}: applied {applied}/{len(edits)} bash_writes={bash_writes} "
                    f"regressions={len(rec.get('regressions', []))} pkg={len(rec.get('caught_pkg', []))} "
                    f"hybrid={len(rec.get('caught_hybrid', []))}",
                    flush=True,
                )
        except Exception as e:  # record and continue
            with open(out_path, "a") as out:
                for arm, _ in runs:
                    out.write(
                        json.dumps(
                            {"arm": arm, "instance_id": iid, "error": str(e)[-800:]}
                        )
                        + "\n"
                    )
            print(f"{iid}: ERROR {str(e)[-300:]}", flush=True)
        finally:
            sh(["git", "worktree", "remove", "--force", wt], mirror, check=False)
            shutil.rmtree(wt, ignore_errors=True)
            shutil.rmtree(gocache, ignore_errors=True)


if __name__ == "__main__":
    main()
