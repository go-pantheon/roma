"""D2 pair soak. Run under verification/ownership/lab/run.py, on macOS."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import runpy
import shutil
import signal
import subprocess as sp
import sys
import tempfile
import threading
import time

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent))
import fixture

ROMA = HERE.parents[2]
ROOT = Path(os.environ.get("PANTHEON_ROOT", ROMA.parent)).resolve()
D2 = ROOT / "verification/ownership"
PAIR = D2 / "pair"
MEMORY = ROOT / "verification/entity/pair"
JANUS = ROOT / "janus"
SPEC = runpy.run_path(str(PAIR / "run.py"))
PACKAGES = SPEC["PACKAGES"]
SOURCES = SPEC["SOURCES"]


def emit(*items):
    print(time.strftime("%Y-%m-%dT%H:%M:%S%z"), *items, flush=True)


def check(ok, reason):
    if not ok:
        raise SystemExit(reason)


def digest(path):
    with path.open("rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()


def dependencies(src, role):
    # An independent Roma checkout may lack initialized submodules.
    for name in ("fabrica-net", "fabrica-kit", "fabrica-util"):
        rel = "deps/" + name
        dep = src / rel
        if not (dep / "go.mod").is_file():
            dep = ROOT / role / rel
        pin = sp.check_output(["git", "rev-parse", "HEAD:" + rel], cwd=src)
        check((dep / "go.mod").is_file() and sp.check_output(["git", "rev-parse", "HEAD"], cwd=dep) == pin
              and not sp.check_output(["git", "status", "--short", "--ignore-submodules=none"], cwd=dep),
              "missing, dirty or mismatched dependency " + role + "/" + rel)
        yield dep


def inputs(formal):
    result = {"d2lab/fixture.py": digest(HERE.parent / "fixture.py")}
    for name, repo in [("roma", ROMA), ("janus", JANUS), ("janus/deps/fabrica-net", JANUS / "deps/fabrica-net"),
                       ("api/api-server", ROOT / "api/api-server")]:
        result[name] = sp.check_output(["git", "rev-parse", "HEAD"], cwd=repo, text=True).strip()
        status = ["git", "status", "--short", "--ignore-submodules=none"]
        if repo == ROMA and not formal:
            status += ["--", ".", ":(exclude)tools/d2lab"]
        check(not sp.check_output(status, cwd=repo), "dirty inputs: " + name)
        if name in PACKAGES:
            for dep in dependencies(repo, name):
                result[name + "/deps/" + dep.name] = sp.check_output(
                    ["git", "rev-parse", "HEAD"], cwd=dep, text=True).strip()
    for folder, paths, prefix in [
            (D2, ["lab/run.py", "lab/probe_test.go", "pair/run.py"] +
             [f"pair/{p}_test.go" for parts in SOURCES.values() for p in parts], "ownership"),
            (MEMORY, ["memory_test.go", "janus_test.go", "roma_test.go"], "entity/pair"),
            (HERE, ["run.py", "testdata/common_test.go", "testdata/janus_test.go", "testdata/roma_test.go"], "soak")]:
        for path in paths:
            result[prefix + "/" + path] = digest(folder / path)
    return result


def build(tmp, role, args, env):
    env = dict(env, GOTMPDIR=str(tmp))
    src = ROMA if role == "roma" else JANUS
    package = PACKAGES[role]
    files = {f"d2_{p}_test.go": PAIR / f"{p}_test.go" for p in SOURCES[role]}
    if role == "roma":
        files["pair_memory_test.go"] = MEMORY / "memory_test.go"
    common = HERE / "testdata/common_test.go"
    if role == "roma":
        shared = tmp / "shared_test.go"
        shared.write_text(common.read_text().replace("package room", "package gate_test", 1))
        common = shared
    files["soak_common_test.go"] = common
    files["soak_test.go"] = HERE / f"testdata/{role}_test.go"
    mapping = {str(src / package / k): str(v) for k, v in files.items()}
    check(not any(Path(p).exists() for p in mapping), "overlay target already exists")
    overlay = tmp / (role + ".json")
    overlay.write_text(json.dumps({"Replace": mapping}))
    binary = tmp / (role + ".test")
    cmd = ["go", "test", "-c", "-mod=readonly", "-overlay=" + str(overlay), "-o", binary]
    if args.race:
        cmd.append("-race")
    deps = list(dependencies(src, role))
    work = tmp / (role + ".work")
    work.write_text("go 1.27.5\n" + "".join(f"use {json.dumps(str(p), ensure_ascii=False)}\n" for p in [src, *deps]))
    sp.run([*cmd, "./" + package], cwd=src, env=dict(env, GOWORK=str(work)), check=True, timeout=180)
    emit(role, "binary sha256", digest(binary))
    if args.lint:
        dst = tmp / role
        dst.mkdir()
        for dep in deps:
            shutil.copytree(dep, dst / "deps" / dep.name, ignore=shutil.ignore_patterns(".git"))
        for item in ("app", "gen", "pkg", "go.mod", "go.sum", ".golangci.yml"):
            path = src / item
            if path.is_dir():
                shutil.copytree(path, dst / item, ignore=shutil.ignore_patterns(".git"))
            elif path.is_file():
                shutil.copyfile(path, dst / item)
        files["entity_pair_test.go"] = MEMORY / f"{role}_test.go"
        for name, source in files.items():
            shutil.copyfile(source, dst / package / name)
        sp.run(["golangci-lint", "run", "./" + package], cwd=dst, env=env, check=True)


def negatives(tmp, env):
    key = "a" * 32
    seeds = ",".join(f"127.0.0.1:{n}" for n in range(52000, 52003))
    env_ok = dict(D2_LAB_ID=key, D2_ETCD_ENDPOINT="127.0.0.1:52003", D2_REDIS_ADDR="127.0.0.1:52004",
                  D2_REDIS_PASSWORD="b" * 48,
                  D2_MONGO_URI=f"mongodb://{seeds}/?replicaSet=d2_{key}&w=majority&readConcernLevel=majority&readPreference=primary")
    fixture.endpoints(env_ok)
    cases = [dict(D2_REDIS_ADDR=addr) for addr in ("localhost:52004", "0.0.0.0:52004", "127.0.0.1:6379", "127.0.0.1:52003")]
    cases += [dict(D2_ETCD_ENDPOINT="127.0.0.1:2379"), dict(D2_LAB_ID="c" * 32),
              dict(D2_MONGO_URI=env_ok["D2_MONGO_URI"].replace(":52001", ":27017"))]
    for change in cases:
        try:
            fixture.endpoints(env_ok | change)
        except RuntimeError:
            continue
        raise SystemExit("invalid endpoint or lab accepted")
    test = sp.run([tmp / "janus.test", "-test.run=^TestSoakRejects$", "-test.v"], env=env,
                  cwd=tmp, stdout=sp.PIPE, text=True, check=True)
    check("--- PASS: TestSoakRejects " in test.stdout, "missing negative checks")
    emit("negative PASS endpoints_and_id=7 rate=1 latency=2 resource=3")


def observe(proc, role, result):
    with proc.stdout:
        for raw in proc.stdout:
            line = raw.strip()
            if line.startswith("--- PASS: TestSoak" + role.title() + " "):
                result["passed"] = True
            bad = ("--- SKIP:", "--- FAIL:", "panic:", "panic recovered:", "WARNING: DATA RACE", "boot revoke unconfirmed",
                   "room drain incomplete", "room activation stopped", "room projection pending")
            if any(x in line for x in bad):
                result["error"] = True
                emit(role, "ERROR", next(x for x in bad if x in line))
            if line.startswith(("SOAK ", "--- FAIL:", "--- SKIP:", "--- PASS: TestSoak", "Error:",
                                "Messages:", "WARNING: DATA RACE", "panic:")) or re.search(
                                    r"(drained workers|soak_\w*test\.go:\d+|soak_test\.go:\d+|room drain incomplete|room activation stopped)", line):
                if not re.search(r"password|token|dsn|secret|://|boot=|[a-f0-9]{48}", line, re.I):
                    emit(role, line[:450])


def run(tmp, args, env):
    def start(role):
        child = dict(env, PANTHEON_SHARDS="2", SOAK_SECONDS=str(args.seconds), SOAK_STEPS=str(int(args.steps)))
        if role == "roma":
            for key in ("LAB_ID", "MONGO_URI", "REDIS_ADDR", "REDIS_PASSWORD", "ETCD_ENDPOINT"):
                child["D2_" + key] = os.environ["D2_" + key]
        cmd = [tmp / (role + ".test"), "-test.v", "-test.run=^TestSoak" + role.title() + "$",
               f"-test.timeout={args.seconds + 120}s"]
        p = sp.Popen(cmd, cwd=tmp, env=child, text=True, stdout=sp.PIPE, stderr=sp.STDOUT)
        result = {}
        thread = threading.Thread(target=observe, args=(p, role, result))
        thread.start()
        procs[role] = p, thread, result

    procs = {}
    try:
        start("roma")
        end = time.monotonic() + 25
        while not (tmp / "ready").exists():
            check(procs["roma"][0].poll() is None and time.monotonic() < end, "Roma startup failed")
            time.sleep(.05)
        start("janus")
        while procs["janus"][0].poll() is None:
            check(procs["roma"][0].poll() is None, "Roma exited early")
            check(not any(r.get("error") for _, _, r in procs.values()), "rejected service or test error")
            time.sleep(.2)
        (tmp / "stop").touch()
        procs["roma"][0].wait(timeout=45)
    finally:
        for role, (p, thread, result) in procs.items():
            if p.poll() is None:
                p.kill()
            p.wait()
            thread.join()
            emit(role, "exit", p.returncode, "passed", result.get("passed", False), "error", result.get("error", False))
    check(all(p.returncode == 0 and r == {"passed": True} for p, _, r in procs.values()), "soak failed")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--seconds", type=int)
    parser.add_argument("--steps", action="store_true", help="3 x 30s at 4/16/32 readers")
    parser.add_argument("--race", action="store_true")
    parser.add_argument("--lint", action="store_true")
    parser.add_argument("--self-test", action="store_true", help="offline build and rejection tests only")
    args = parser.parse_args()
    if args.steps and args.seconds is not None:
        parser.error("--steps sets the duration")
    args.seconds = 90 if args.steps else (10 if args.seconds is None else args.seconds)
    check(args.seconds in (10, 20) or 30 <= args.seconds <= 3600 and args.seconds % 30 == 0,
          "expected 10, 20 or a multiple of 30 up to 3600 seconds")
    if not args.self_test:
        emit("lab_verified", fixture.verify_lab())
    formal = not args.self_test and args.seconds >= 1800
    emit("mode", "offline" if args.self_test else "steps" if args.steps else "soak" if formal else "preflight",
         "seconds", args.seconds, "race", args.race)
    before = inputs(formal)
    for name, sha in before.items():
        emit("input", name, sha)
    env = {k: v for k, v in os.environ.items() if not k.startswith(("D2_", "PAIR_"))}
    env["GOWORK"] = "off"
    with tempfile.TemporaryDirectory(prefix="d2-soak-") as path:
        tmp = Path(path).resolve()
        for role in PACKAGES:
            build(tmp, role, args, env)
        negatives(tmp, env)
        if not args.self_test:
            run(tmp, args, env)
    after = inputs(formal)
    for name, sha in after.items():
        emit("after", name, sha)
    check(before == after, "input changed during run")
    emit("PASS unchanged_inputs", len(after))


def interrupted(sig, _frame):
    raise SystemExit(128 + sig)


if __name__ == "__main__":
    for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
        signal.signal(sig, interrupted)
    main()
