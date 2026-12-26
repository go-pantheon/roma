"""Run bounded real-storage profiles as the direct child of the D2 lab."""
import argparse
import gzip
import json
import os
from pathlib import Path
import runpy
import signal
import tempfile

from run import HERE, ROOT, build, exercise, inputs, interrupt, require

# profile, measured visitors, Hz per visitor, seconds before downshift
CASES = {
    "smoke": ("spread", 16, 2, 5),
    "light": ("spread", 128, 1, 15),
    "g32": ("spread", 32, 25, 15),
    "g64": ("spread", 64, 25, 15),
    "g128": ("spread", 128, 25, 15),
    "below": ("hot", 16, 17, 35),
    "above": ("hot", 12, 23, 35),
    "peak": ("hot", 32, 25, 12),
}


def validate(result, case):
    counts = result["counts"]
    rooms, extra = (16, 0) if result["profile"] == "spread" else (2, 2)
    visitors = result["clients"] + extra
    store = result["storage"]
    require(store["drained"] and store["rooms"] == store["released"] == rooms and store["leases"] == 0,
            "incomplete storage verification")
    reports = result["reports"]
    require(reports and len(result["events"]) == len(result["plan"]), "incomplete run")
    ok = sum(r["OK"] for r in reports)
    rejected = sum(r["Rejected"] for r in reports)
    require(counts["visitors"] == visitors and counts["rooms"] == rooms and counts["exhausted"] == 0
            and counts["details"] == ok + visitors and counts["rejected"] == rejected, "gateway accounting")
    overload = case in ("above", "peak")
    require(result["passed"] is not overload and (result["load_exit"] == 1 if overload else result["load_exit"] == 0)
            and (rejected > 0) == overload, "unexpected boundary")
    for r in reports:
        group = r["Group"].split("/")[-1]
        require(r["Errors"] == r["Timeout"] == 0 and r["OK"] + r["Rejected"] >= r["Planned"] * .95,
                "unaccounted rejection, timeout or missed slots")
        if not overload or group not in ("hot", "transition"):
            require(r["Passed"] and (group not in ("cold", "recovery") or r["OK"] == r["Planned"]),
                    "failed steady window: " + r["Group"])
    for role in ("load", "janus", "roma"):
        previous, busy = None, False
        for row in result["samples"]:
            r = row[role]
            require(r["rss_bytes"] <= 1 << 30 and r["fd_count"] <= 512, "resource budget reached")
            if previous:
                elapsed = (row["elapsed_ns"] - previous["elapsed_ns"]) / 1e9
                cores = (r["cpu_seconds"] - previous[role]["cpu_seconds"]) / elapsed
                require(not (busy and cores > 3.4), "CPU budget reached")
                busy = cores > 3.4
            previous = row
    return ok, rejected


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", required=True, type=Path)
    parser.add_argument("--dev", action="store_true")
    parser.add_argument("--race", action="store_true")
    parser.add_argument("cases", nargs="+", choices=CASES)
    args = parser.parse_args()
    signal.signal(signal.SIGTERM, interrupt)
    fixture = runpy.run_path(str(HERE.parent / "d2lab/fixture.py"))
    token = fixture["verify_lab"]()
    directory = runpy.run_path(str(ROOT / "verification/ownership/lab/run.py"))["directory"](token)
    pids = [int((directory / (exe + ".pid")).read_text()) for exe in ("postgres", "redis-server")]
    before = inputs(args.dev)
    args.out.mkdir(mode=0o700)
    print("LAB", token, "native", *pids, "candidate", before["roma"], flush=True)
    with tempfile.TemporaryDirectory(prefix="storage-build-") as folder:
        build_dir = Path(folder)
        binaries = build(build_dir, args.race)
        for i, case in enumerate(args.cases):
            profile, n, hz, seconds = CASES[case]
            plan = argparse.Namespace(clients=n, hz=hz, seconds=seconds, burst=False, window=5)
            with tempfile.TemporaryDirectory(dir=folder) as name:
                tmp = Path(name)
                for f in ("load", "pressure", "roma.test", "janus.test"):
                    (tmp / f).symlink_to(build_dir / f)
                result = exercise(tmp, plan, profile)
            require(inputs(args.dev) == before and not tmp.exists(), "inputs changed or cleanup failed")
            result.update(vars(plan), case=case, lab=token, head=before["roma"], janus=before["janus"],
                          dev=args.dev, race=args.race, cleanup=True, inputs=before, binaries=binaries)
            with gzip.open(args.out / f"{i:02d}-{case}.json.gz", "xt") as out:
                json.dump(result, out, separators=(",", ":"))
            ok, rejected = validate(result, case)
            print("MEASURED", i, case, "ok", ok, "rejected", rejected, flush=True)
    print("COMPLETE", token, flush=True)


if __name__ == "__main__":
    main()
