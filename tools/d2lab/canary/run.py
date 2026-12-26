"""Rehearse blue D2 room replacement inside verification/ownership/lab/run.py."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import subprocess as sp
import sys
import tempfile
import time

HERE = Path(__file__).resolve().parent
ROMA = HERE.parents[2]
ROOT = Path(os.environ.get("PANTHEON_ROOT", ROMA.parent)).resolve()
LAB = ROOT / "verification/ownership/lab"
GATE = "app/room/internal/app/room/gate"
MODULES = ("fabrica-kit", "fabrica-util", "fabrica-net")
sys.path.insert(0, str(HERE.parent))
import fixture


def check(condition, message):
    if not condition:
        raise SystemExit(message)


# Defer cancellation until a child is owned or a filesystem operation
# completes. A second signal must not interrupt cleanup.
cancel_signal = None


def cancel(sig, _frame):
    global cancel_signal
    if cancel_signal is None:
        cancel_signal = sig


def checkpoint():
    if cancel_signal is not None:
        raise SystemExit(128 + cancel_signal)


def terminate_group(proc):
    # Only the new session created by run_child. The compiler and the
    # short-lived crash worker can both have a descendant of their own.
    try:
        os.killpg(proc.pid, signal.SIGTERM)
        # Wait for pipe EOF as well as the process. Descendants inherit
        # the build output pipe, even if the group leader exits first.
        try:
            proc.communicate(timeout=2)
        except sp.TimeoutExpired:
            os.killpg(proc.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass
    finally:
        proc.wait()


def run_child(argv, *, timeout=180, check=False, **kwargs):
    checkpoint()
    with sp.Popen(argv, start_new_session=True, stdout=sp.PIPE, stderr=sp.STDOUT,
                  text=True, **kwargs) as proc:
        end = time.monotonic() + timeout
        try:
            while True:
                checkpoint()
                remaining = end - time.monotonic()
                if remaining <= 0:
                    raise sp.TimeoutExpired(argv, timeout)
                try:
                    stdout, stderr = proc.communicate(timeout=min(0.2, remaining))
                    break
                except sp.TimeoutExpired:
                    continue
        except BaseException:
            terminate_group(proc)
            raise
    checkpoint()
    result = sp.CompletedProcess(argv, proc.returncode, stdout, stderr)
    if check:
        if stdout:
            print(stdout, end="", flush=True)
        result.check_returncode()
    return result


def output(*args):
    return sp.check_output(args, text=True, timeout=30, stderr=sp.DEVNULL).strip()


def sha(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def modules():
    for name in MODULES:
        rel = Path("deps") / name
        src = ROMA / rel
        if not (src / "go.mod").is_file():
            src = ROOT / "roma" / rel
        yield rel, src


def inputs():
    refs = {}
    for label, src in [("roma", ROMA), ("janus", ROOT/"janus"), ("api", ROOT/"api/api-server"),
                       ("network", ROOT/"janus/deps/fabrica-net"), *modules()]:
        refs[str(label)] = output("git", "-C", src, "rev-parse", "HEAD")
        if isinstance(label, Path):
            pin = output("git", "-C", ROMA, "rev-parse", "HEAD:"+str(label))
            check(refs[str(label)] == pin, "different submodule revision")
            check(not output("git", "-C", src, "status", "--short"), "dirty dependency")
    check(not output("git", "-C", ROMA, "status", "--short", "--",
                     "app", "gen", "pkg", "go.mod", "go.sum"), "changed application inputs")
    files = [*sorted((HERE/"testdata").glob("*.go")), HERE/"run.py", HERE/"test_run.py", HERE.parent/"fixture.py", LAB/"run.py", LAB/"probe_test.go"]
    return {"refs":refs, "go":output("go", "version"),
            "sha256":{str(p.relative_to(ROMA) if p.is_relative_to(ROMA) else p.relative_to(ROOT)):sha(p)
                      for p in files}}


def build(tmp, lint):
    src = tmp/"roma"
    src.mkdir()
    for folder in ("app", "pkg", "gen"):
        checkpoint()
        shutil.copytree(ROMA/folder, src/folder)
    for name in ("go.mod", "go.sum", ".golangci.yml"):
        shutil.copyfile(ROMA/name, src/name)
    for rel, dep in modules():
        checkpoint()
        shutil.copytree(dep, src/rel, ignore=shutil.ignore_patterns(".git"))
    mapping = {}
    for f in sorted((HERE/"testdata").glob("*.go")):
        target = src / (GATE if f.name.endswith("_test.go") else "pkg/ownership") / ("canary_"+f.name)
        check(not target.exists(), "overlay collision")
        mapping[str(target)] = str(f)
    overlay = tmp/"overlay.json"
    overlay.write_text(json.dumps({"Replace":mapping}))
    binary = tmp/"canary.test"
    env = dict(os.environ, GOWORK="off", GOPROXY="off", GOTOOLCHAIN="local", GOTMPDIR=str(tmp))
    check(not output("gofmt", "-l", *mapping.values()), "gofmt required")
    run_child(["go", "test", "-mod=readonly", "-race", "-c", f"-overlay={overlay}",
            "-o", binary, "./"+GATE], env=env, cwd=src, check=True)
    if lint:
        for dest, origin in mapping.items():
            shutil.copyfile(origin, dest)
        run_child(["golangci-lint", "run", "--allow-parallel-runners", "./"+GATE,
                "./pkg/ownership"], env=env, cwd=src, check=True)
    return binary


def validate_log(log, short):
    targets = [0, 1, 0] if short else [0, 1, 10, 0, 1, 10, 50, 100]
    waves = re.findall(r"step=(\d+) old=(\d+) new=(\d+) verified=100 version=(\d+) receipts=100 projected=100", log)
    expected = [(str(i), str(100-p), str(p), str(i+2)) for i, p in enumerate(targets)]
    check(waves == expected, "incomplete or unexpected rollout")
    check(f"drained=100 final_version={len(targets)+1}" in log and
          "cleanup database=0 directory=0 boots=0 challenges=0" in log, "missing cleanup")
    fences = re.findall(r"drain_rejected=1 premature_claim_denied=1 released=(\d+) late_local_and_mongo_rejected=(\d+)", log)
    sizes = [1, 1] if short else [1, 9, 1, 9, 1, 9, 40, 50]
    check(fences == [(str(n), str(n)) for n in sizes], "missing handoff evidence")
    if not short:
        check("child_exit=37" in log and "epoch=1->2 version=2->2->3 stale_save_rejected=1" in log,
              "missing expiry recovery")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true", help="offline build, lint and negative controls")
    parser.add_argument("--short", action="store_true", help="exercise 0-1-0 without a crash")
    args = parser.parse_args()
    token = "" if args.check else fixture.verify_lab()
    before = inputs()
    print("inputs", json.dumps(before, sort_keys=True), flush=True)
    with tempfile.TemporaryDirectory(prefix="d2-canary-") as folder:
        tmp = Path(folder).resolve()
        binary = build(tmp, args.check)
        digest = sha(binary)
        print("binary", digest, flush=True)
        env = {k:v for k,v in os.environ.items() if not k.startswith(("D2_", "CANARY_"))}
        env.update(GORACE="halt_on_error=1")
        tests = ["TestOracle"]
        if not args.check:
            check(token == fixture.verify_lab(), "lab identity changed")
            for key in ("LAB_ID", "MONGO_URI", "ETCD_ENDPOINT", "REDIS_ADDR", "REDIS_PASSWORD"):
                env["D2_"+key] = os.environ["D2_"+key]
            env.update(CANARY_VERIFIED=token, CANARY_DB=f"canary_{token}_{secrets.token_hex(6)}",
                       CANARY_MODE="short" if args.short else "full")
            tests.append("TestCanary")
        result = run_child([binary, "-test.timeout=150s", "-test.v", "-test.run=^("+"|".join(tests)+")$"],
                        cwd=tmp, env=env, timeout=165)
        log = result.stdout
        for key in ("D2_REDIS_PASSWORD", "D2_MONGO_URI"):
            if env.get(key):
                log = log.replace(env[key], "[redacted]")
        print(log, end="", flush=True)
        after = inputs()
        after_digest = sha(binary)
        print("inputs_after", json.dumps(after, sort_keys=True), flush=True)
        print("binary_after", after_digest, flush=True)
        check(before == after and digest == after_digest, "input drift")
        check(result.returncode == 0 and "--- SKIP" not in log and "DATA RACE" not in log and
              all(f"--- PASS: {name} " in log for name in tests), "failed or missing canary case")
        if not args.check:
            validate_log(log, args.short)
            print("verified_lab", token, "mode", env["CANARY_MODE"], flush=True)


if __name__ == "__main__":
    signals = (signal.SIGTERM, signal.SIGHUP, signal.SIGINT)
    previous = {sig: signal.signal(sig, cancel) for sig in signals}
    try:
        main()
    finally:
        for sig, handler in previous.items():
            signal.signal(sig, handler)
        checkpoint()
