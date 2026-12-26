"""Build and run an isolated TCP/WS visitor workload on loopback."""
import argparse
import contextlib
import hashlib
import json
import os
from pathlib import Path
import runpy
import signal
import subprocess as sp
import sys
import tempfile
import time

import resources

HERE = Path(__file__).resolve().parent
ROMA = HERE.parents[1]
ROOT = Path(os.environ.get("PANTHEON_ROOT", ROMA.parent)).resolve()
JANUS = ROOT / "janus"
PAIR = ROOT / "verification/ownership/pair"
SPEC = runpy.run_path(str(PAIR / "run.py"))
DEPS = runpy.run_path(str(ROMA / "tools/d2lab/soak/run.py"))["dependencies"]
ROLES = {"roma": ROMA, "janus": JANUS}


def require(condition, msg):
    if not condition:
        raise RuntimeError(msg)


def digest(path):
    with path.open("rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()


def inputs(dev):
    state = {}
    for role, src in ROLES.items():
        status = ["git", "status", "--porcelain", "--ignore-submodules=none"]
        if role == "roma" and dev:
            status += ["--", ".", ":(exclude)tools/capacity"]
        require(not sp.check_output(status, cwd=src), role + " dirty")
        state[role] = sp.check_output(["git", "rev-parse", "HEAD"], text=True, cwd=src).strip()
        for dep in DEPS(src, role):
            state[role + "/" + dep.name] = sp.check_output(
                ["git", "rev-parse", "HEAD"], cwd=dep, text=True).strip()
    for base, folder in [(ROOT, PAIR), (ROOT, ROOT / "verification/entity/pair"), (ROMA, HERE)]:
        for path in sorted(folder.rglob("*")):
            if path.suffix in (".py", ".go", ".in"):
                state[str(path.relative_to(base))] = digest(path)
    return state


def build(tmp, race):
    flags = ["-mod=readonly", *(["-race"] if race else [])]
    binaries = {}
    for role, src in ROLES.items():
        work = tmp / (role + ".work")
        # A detached review copy has no deps tree. Relative replacements in
        # the main module and the three original submodules then disagree.
        replacements = "".join(f"replace github.com/go-pantheon/{dep.name} => {json.dumps(str(dep), ensure_ascii=False)}\n"
                               for dep in DEPS(src, role))
        work.write_text(f"go 1.27.5\nuse {json.dumps(str(src), ensure_ascii=False)}\n" + replacements)
        env = dict(os.environ, GOWORK=str(work))
        if role == "roma":
            for name, pkg in [("load", "cmd/load"), ("pressure", "pressure/cmd")]:
                binaries[name] = tmp / name
                sp.run(["go", "build", *flags, "-o", tmp / name, "./tools/capacity/" + pkg],
                       env=env, cwd=src, timeout=180, check=True)
        package = SPEC["PACKAGES"][role]
        files = {f"d2_{part}_test.go": PAIR / f"{part}_test.go" for part in SPEC["SOURCES"][role]}
        if role == "roma":
            files["pair_memory_test.go"] = ROOT / "verification/entity/pair/memory_test.go"
            extra = HERE / "testdata/stores_test.go"
            if extra.exists():
                files["capacity_stores_test.go"] = extra
        template = (HERE / "testdata/runtime.go.in").read_text()
        shared = tmp / f"{role}_runtime_test.go"
        shared.write_text(template.replace("package PACKAGE", "package gate_test" if role == "roma" else "package room", 1))
        files["capacity_runtime_test.go"] = shared
        files[f"capacity_{role}_test.go"] = HERE / f"testdata/{role}_test.go"
        mapping = {str(src / package / name): str(path) for name, path in files.items()}
        require(not any(Path(k).exists() for k in mapping), "overlay collision")
        overlay = tmp / f"{role}.json"
        overlay.write_text(json.dumps({"Replace": mapping}))
        binaries[role] = tmp / (role + ".test")
        sp.run(["go", "test", "-c", *flags, "-overlay=" + str(overlay), "-o", binaries[role], "./" + package],
               env=env, cwd=src, timeout=180, check=True)
    return {k: digest(v) for k, v in binaries.items()}


@contextlib.contextmanager
def child(cmd, tmp, env, output, stdin=None, stop=None):
    with output.open("wb") as log:
        p = sp.Popen(cmd, cwd=tmp, env=env, stdin=stdin or sp.DEVNULL, stdout=log)
        try:
            yield p
        finally:
            if p.poll() is None:
                if stop:
                    stop.touch()
                else:
                    p.terminate()
            try:
                p.wait(timeout=12)
            except sp.TimeoutExpired:
                p.kill()
                p.wait()
                raise


@contextlib.contextmanager
def service(tmp, env, role):
    name = "TestCapacity" + role.title()
    cmd = [tmp / (role + ".test"), "-test.v", "-test.run=^" + name + "$", "-test.timeout=200s"]
    path = tmp / (role + ".log")
    ready = tmp / ("ready" if role == "roma" else "clients.json")
    with child(cmd, tmp, env, path, stop=tmp / (role + ".stop")) as p:
        deadline = time.monotonic() + 15
        while not ready.exists():
            if p.poll() is not None or time.monotonic() > deadline:
                raise RuntimeError(f"{name} startup failed: {path.read_text()[-1500:]}")
            time.sleep(.02)
        yield p
    log = path.read_text()
    require(p.returncode == 0 and "--- PASS: " + name + " " in log and "panic recovered:" not in log,
            f"{name} failed: {log[-1500:]}")


def collect(processes, seconds):
    samples = []
    # The generator schedules the first request 100ms after the warmup marker.
    # Sample near the middle of each measured second, never during login.
    start = time.monotonic_ns()
    for i in range(seconds):
        target = start + 600_000_000 + i * 10**9
        time.sleep(max(0, (target - time.monotonic_ns()) / 10**9))
        row = {"elapsed_ns": time.monotonic_ns() - start}
        require(row["elapsed_ns"] - i * 10**9 < 10**9, "missed resource sample")
        for key, proc in processes.items():
            require(proc.poll() is None, key + " exited before end of load")
            row[key] = resources.sample(proc.pid)
        samples.append(row)
    return samples


def timing(events, clients, burst):
    # Outstanding client calls include codec and validation. This is not actor depth.
    edges, batches = [], {}
    for e in events:
        if e["Outcome"].startswith("missed_"):
            continue
        edges.extend(((e["Sent"], 1), (e["End"], -1)))
        if burst:
            batches.setdefault((e["ID"] - 1) // clients, []).append(e["Sent"])
    peak = current = 0
    for _, change in sorted(edges):
        current += change
        peak = max(peak, current)
    result = {"client_peak": peak}
    if burst:
        valid = sum(len(v) == clients and max(v) - min(v) <= 2_000_000 for v in batches.values())
        result.update(aligned_batches=valid, batches=len(events) // clients)
    return result


def check_runtime(rows, seconds):
    ticks = rows[:-1]
    require(len(ticks) >= seconds + 1 and rows[-1]["final"] is True
            and all(not r["final"] and r["elapsed_ns"] // 10**9 == i for i, r in enumerate(ticks))
            and ticks[-1]["elapsed_ns"] < rows[-1]["elapsed_ns"] < len(ticks) * 10**9
            and all(r["goroutines"] > 0 for r in rows), "invalid runtime sample series")


def exercise(tmp, args, profile=None, *, ordered=False):
    env = {k: v for k, v in os.environ.items() if not k.startswith(("D2_", "PAIR_", "CAPACITY_"))}
    env.update(PAIR_MODE="memory", PANTHEON_SHARDS="2", CAPACITY_CLIENTS=str(args.clients))
    duration = max(35, args.seconds + 5) + 10 if profile == "hot" else args.seconds
    if profile:
        env.update(PAIR_MODE="real", CAPACITY_PROFILE=profile)
    gateway = dict(env, CAPACITY_ORDERED="1") if profile and ordered else env
    backend = env.copy()
    if profile:
        for key in ("LAB_ID", "MONGO_URI", "REDIS_ADDR", "REDIS_PASSWORD", "ETCD_ENDPOINT"):
            backend["D2_" + key] = os.environ["D2_" + key]
    pressure = json.loads(sp.check_output([tmp / "pressure"], cwd=tmp, env=env, timeout=15))
    require(pressure["passed"] is True, "pressure failed")
    cmd = [tmp / "load", "-hz", str(args.hz), "-seconds", str(args.seconds), "-window", str(args.window)]
    if args.burst:
        cmd.append("-burst")
    output = tmp / "observed.json"
    with service(tmp, backend, "roma") as roma, service(tmp, gateway, "janus") as janus:
        config = tmp / "clients.json"
        with config.open("rb") as f, child(cmd, tmp, env, output, stdin=f) as load:
            if profile:
                times = json.loads(config.read_bytes())["times"]
                (tmp / "warm.tmp").write_text(json.dumps(times))
            config.unlink()
            deadline = time.monotonic() + 20
            while not output.stat().st_size:
                require(load.poll() is None and time.monotonic() < deadline, "load warmup failed")
                time.sleep(.005)
            if profile:
                (tmp / "warm.tmp").rename(tmp / "warm")
            samples = collect(dict(roma=roma, janus=janus, load=load), duration)
            load.wait(timeout=25)
        require(output.stat().st_size > 0, "no measurement")
        result = json.loads(output.read_bytes())
    result.update(pressure=pressure, samples=samples, counts=json.loads((tmp / "counts.json").read_text()))
    result["runtimes"] = {role: [json.loads(s) for s in (tmp / (role + ".ndjson")).read_text().splitlines()]
                          for role in ROLES}
    for rows in result["runtimes"].values():
        check_runtime(rows, duration)
    result.update(timing(result["events"], args.clients, args.burst))
    ok = sum(r["OK"] for r in result["reports"] or [])
    if profile:
        result.update(storage=json.loads((tmp / "storage.json").read_text()), profile=profile,
                      duration=duration, load_exit=load.returncode)
        return result
    result["passed"] = (load.returncode == 0 and result["passed"] is True and
                        (not args.burst or result["aligned_batches"] == args.hz * args.seconds) and
                        result["counts"] == dict(visitors=args.clients, details=ok + args.clients))
    return result


def interrupt(signum, _frame):
    signal.signal(signum, signal.SIG_IGN)
    raise InterruptedError("capacity run interrupted")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--race", action="store_true")
    parser.add_argument("--dev", action="store_true", help="allow uncommitted tools, not for acceptance")
    parser.add_argument("--compile-only", action="store_true")
    parser.add_argument("--clients", type=int, default=8)
    parser.add_argument("--seconds", type=int, default=30)
    parser.add_argument("--window", type=int, default=5)
    parser.add_argument("--hz", type=int, default=25)
    parser.add_argument("--burst", action="store_true")
    args = parser.parse_args()
    require(2 <= args.clients <= 128 and args.clients % 2 == 0 and 1 <= args.seconds <= 120
            and 1 <= args.window <= 30 and 1 <= args.hz <= 25, "invalid plan")
    signal.signal(signal.SIGTERM, interrupt)
    before = inputs(args.dev)
    with tempfile.TemporaryDirectory(prefix="capacity-") as path:
        tmp = Path(path)
        binaries = build(tmp, args.race)
        result = {} if args.compile_only else exercise(tmp, args)
    require(before == inputs(args.dev) and not tmp.exists(), "inputs changed or cleanup incomplete")
    result.update(vars(args), head=before["roma"], janus=before["janus"], binaries=binaries,
                  inputs=before, cleanup=True)
    print(json.dumps(result, separators=(",", ":")))
    return 0 if args.compile_only or result["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
