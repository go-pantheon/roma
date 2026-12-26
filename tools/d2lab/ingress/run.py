"""Run the D2 gateway cutover inside verification/ownership/lab/run.py."""
import argparse
from contextlib import ExitStack
import hashlib
import json
import os
from pathlib import Path
import re
import runpy
import signal
import subprocess as sp
import sys
import tempfile
import time

HERE = Path(__file__).resolve().parent
ROMA = HERE.parents[2]
sys.path.insert(0, str(HERE.parent))
import fixture

ROOT = fixture.ROOT
PAIR = ROOT / "verification/ownership/pair"
LAB = PAIR.parent / "lab/run.py"
FIX = runpy.run_path(str(PAIR / "run.py"))
REPOS = {"janus": ROOT / "janus", "roma": ROMA}
CLEAN = {k: v for k, v in os.environ.items() if not k.startswith(("D2_", "PAIR_"))}
LOCAL = "127.0.0.1:"


def check(ok, message):
    if not ok:
        raise RuntimeError(message)


def git(src, *args):
    return sp.check_output(["git", *args], cwd=src, text=True, env=CLEAN).strip()


def inputs(role):
    src = REPOS[role]
    files = {f"d2_{part}_test.go": PAIR / f"{part}_test.go" for part in FIX["SOURCES"][role]}
    if role == "roma":
        files["pair_memory_test.go"] = FIX["MEM"] / "memory_test.go"
    files["d2_ingress_test.go"] = HERE / "testdata" / f"{role}_test.go"
    deps = []
    for name in ("fabrica-kit", "fabrica-net", "fabrica-util"):
        sub = "deps/" + name
        dep = src / sub
        if not (dep / "go.mod").exists():
            dep = ROOT / role / sub
        check(git(src, "rev-parse", "HEAD:" + sub) == git(dep, "rev-parse", "HEAD")
              and not git(dep, "status", "--porcelain"), "unmatched or dirty " + sub)
        deps.append(dep)
    return files, deps


def fingerprint():
    result = {"go": sp.check_output(["go", "version"], text=True, env=CLEAN).strip()}
    sources = {LAB, LAB.parent / "probe_test.go", PAIR / "run.py", HERE / "run.py", Path(fixture.__file__)}
    for role, src in REPOS.items():
        files, deps = inputs(role)
        sources.update(files.values())
        check(not git(src, "status", "--porcelain", "--", "app", "pkg", "gen", "go.mod", "go.sum"),
              "dirty application inputs: " + role)
        result[role] = git(src, "rev-parse", "HEAD")
        for dep in deps:
            result[role + "/" + dep.name] = git(dep, "rev-parse", "HEAD")
        result[role + "/api/server"] = git(src, "rev-parse", "HEAD:api/server")
    for f in sources:
        key = f.relative_to(ROMA) if f.is_relative_to(ROMA) else f.relative_to(ROOT)
        result[str(key)] = hashlib.sha256(f.read_bytes()).hexdigest()
    check(result["roma/api/server"] == result["janus/api/server"], "protocol pins differ")
    return result


def build(tmp, role):
    files, deps = inputs(role)
    src = REPOS[role]
    package = FIX["PACKAGES"][role]
    work = tmp / (role + ".work")
    # An independent checkout may have empty gitlinks. Resolve the three pinned
    # modules once, without inheriting conflicting relative replaces from them.
    replacements = "".join(f"replace github.com/go-pantheon/{p.name} => {json.dumps(str(p), ensure_ascii=False)}\n"
                           for p in deps)
    work.write_text(f"go 1.27.5\nuse {json.dumps(str(src), ensure_ascii=False)}\n" + replacements)
    overlay = tmp / (role + ".json")
    mapping = {str(src / package / k): str(v) for k, v in files.items()}
    check(not any(Path(k).exists() for k in mapping), "overlay would replace existing source")
    overlay.write_text(json.dumps({"Replace": mapping}))
    binary = tmp / (role + ".test")
    sp.run(["go", "test", "-race", "-c", f"-overlay={overlay}", "-o", binary, "./" + package],
           cwd=src, env=dict(CLEAN, GOWORK=str(work), GOTMPDIR=str(tmp)), check=True, timeout=180)
    with binary.open("rb") as f:
        print(role, "race binary sha256", hashlib.file_digest(f, "sha256").hexdigest(), flush=True)


def args(tmp, role, test):
    return [tmp / (role + ".test"), "-test.v", "-test.timeout=65s", "-test.run=^TestIngress" + test + "$"]


def passed(test, code, log):
    for line in log.splitlines():
        if (re.search(r"_test.go:\d+: ingress ", line) or line.startswith(("--- PASS:", "--- FAIL:"))
                or code and re.search(r"_test.go:\d+$|--- FAIL|WARNING: DATA RACE", line)):
            print(line)
    errors = ("--- SKIP:", "panic recovered:", "DATA RACE", "room drain incomplete", "boot revoke unconfirmed")
    return code == 0 and f"--- PASS: TestIngress{test} " in log and not any(s in log for s in errors)


def self_test(tmp):
    run = sp.run(args(tmp, "roma", "Checks"), cwd=tmp, env=CLEAN, capture_output=True, text=True, timeout=15)
    check(passed("Checks", run.returncode, run.stdout), "binding controls failed")
    token = "a" * 32
    uri = "mongodb://127.0.0.1:50101,127.0.0.1:50102,127.0.0.1:50103/"
    env = dict(D2_LAB_ID=token, D2_REDIS_PASSWORD="b" * 48, D2_ETCD_ENDPOINT=LOCAL + "50104",
               D2_REDIS_ADDR=LOCAL + "50105",
               D2_MONGO_URI=uri + f"?replicaSet=d2_{token}&w=majority&readConcernLevel=majority&readPreference=primary")
    fixture.endpoints(env)
    for key, bad in [("D2_LAB_ID", "c" * 32), ("D2_REDIS_ADDR", LOCAL + "6379"),
                     ("D2_ETCD_ENDPOINT", "192.0.2.1:50104"),
                     ("D2_MONGO_URI", env["D2_MONGO_URI"].replace("50102", "27017"))]:
        try:
            fixture.endpoints({**env, key: bad})
        except RuntimeError:
            continue
        raise RuntimeError("failed to reject " + key)
    print("ingress rejected wrong lab, default ports, non-loopback and session/token mutations", flush=True)


def stop(p):
    if p.poll() is None:
        p.terminate()
        try:
            p.wait(timeout=3)
        except sp.TimeoutExpired:
            p.kill()
            p.wait()


def exercise(tmp):
    children = {}
    with ExitStack() as stack:
        def start(name, role, test, env):
            out = stack.enter_context((tmp / name).open("wb"))
            p = sp.Popen(args(tmp, role, test), cwd=tmp, env=env, stdout=out, stderr=sp.STDOUT)
            children[name] = p
            stack.callback(stop, p)
            print("ingress", name, "pid", p.pid, flush=True)
            return p

        env = dict(CLEAN, PAIR_MODE="real", PANTHEON_SHARDS="2", NO_PROXY="127.0.0.1,localhost")
        keys = ("D2_LAB_ID", "D2_MONGO_URI", "D2_ETCD_ENDPOINT", "D2_REDIS_ADDR", "D2_REDIS_PASSWORD")
        roma = start("backend", "roma", "Roma", {**env, **{k: os.environ[k] for k in keys}})
        deadline = time.monotonic() + 50
        while not (tmp / "ready").exists():
            check(roma.poll() is None and time.monotonic() < deadline, "Roma not ready")
            time.sleep(.02)
        for node in "BA":
            start(node, "janus", "Gate", dict(env, INGRESS_NODE=node))
        while any(children[k].poll() is None for k in "AB"):
            if roma.poll() is not None or any(children[k].poll() not in (None, 0) for k in "AB"):
                break
            check(time.monotonic() < deadline, "ingress deadline exceeded")
            time.sleep(.03)
        (tmp / "stop").touch()
        failed = []
        for name in ("A", "B", "backend"):
            code = children[name].wait(timeout=15)
            test = "Roma" if name == "backend" else "Gate"
            if not passed(test, code, (tmp / name).read_text()):
                failed.append(name)
        check(not failed, "failed processes: " + ", ".join(failed))
    print("ingress three processes exited successfully", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--self-test", action="store_true", help="compile overlays and run offline controls only")
    opts = parser.parse_args()
    if not opts.self_test:
        token = fixture.verify_lab()
        print("ingress verified isolated lab", token, flush=True)
    before = fingerprint()
    print("inputs", json.dumps(before, sort_keys=True), flush=True)
    with tempfile.TemporaryDirectory(prefix="d2-ingress-") as d:
        tmp = Path(d).resolve()
        for role in REPOS:
            build(tmp, role)
        self_test(tmp)
        if not opts.self_test:
            check(fixture.verify_lab() == token, "lab changed during build")
            exercise(tmp)
    check(not tmp.exists() and before == fingerprint(), "input drift or temporary directory retained")
    print("ingress PASS inputs unchanged, temporary directory removed")


def interrupted(number, _frame):
    raise SystemExit(128 + number)


if __name__ == "__main__":
    for sig in (signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, interrupted)
    main()
