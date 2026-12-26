"""Run bounded real-storage profiles as the direct child of the D2 lab."""
import argparse
from collections import Counter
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
ORDERED_CASES = {
    "smoke": CASES["smoke"],
    "read272": CASES["below"],
    "read276": CASES["above"],
    "read800": CASES["peak"],
    "readLong": ("hot", 32, 25, 35),
    "g128": CASES["g128"],
}
ALL_CASES = CASES | ORDERED_CASES


def check_windows(reports, case, plan, window):
    width = window * 10**9
    expected = Counter((s["Group"], s["Due"] // width * width) for s in plan)
    phases = {r["Group"].split("/")[-1] for r in reports}
    required = {"spread"} if ALL_CASES[case][0] == "spread" else {"hot", "cold", "transition", "recovery"}
    require(phases == required, "incomplete phases")
    overload = case in ("above", "peak")
    if overload:
        require(any(r["OK"] > 0 and r["Group"].endswith("/hot") for r in reports), "no main successes")
        require(any(r["Group"].endswith("/hot") and r["Rejected"] > 0 for r in reports),
                "main load did not reach the command window")
    for r in reports:
        group = r["Group"].split("/")[-1]
        sent = r["OK"] + r["Rejected"]
        require(r["Planned"] > 0 and expected.pop((r["Group"], r["Start"]), 0) == r["Planned"],
                "unexpected window: " + r["Group"])
        require(r["Errors"] == r["Timeout"] == 0 and sent * 100 >= r["Planned"] * 95
                and sent + r["MissedBusy"] + r["MissedLate"] == r["Planned"], "unaccounted requests")
        if group in ("cold", "transition", "recovery"):
            require(sent == r["Planned"], "missed slot: " + r["Group"])
        if not overload or group not in ("hot", "transition"):
            require(r["Passed"] and not r["Rejected"], "failed steady window: " + r["Group"])
    require(not expected, "missing report")


def check_ordered(counts, visitors):
    # Janus checks every ordinal from 1, including the warmup on each connection.
    for key in ("by_uid_ordered", "by_uid_ok", "by_uid_rejected"):
        values = counts.get(key)
        require(type(values) is list and len(values) == visitors and all(type(v) is int for v in values),
                "invalid " + key)
    tails = counts["by_uid_ordered"]
    require(all(v > 0 for v in tails) and tails == counts["by_uid_ok"] and sum(tails) == counts["details"],
            "ordered reads do not match visitor successes including warmup")
    require(not any(counts["by_uid_rejected"]), "ordered read rejected")


def validate(result, case, *, ordered=False):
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
    if ordered:
        check_ordered(counts, visitors)
    overload = case in ("above", "peak")
    require(result["passed"] is not overload and (result["load_exit"] == 1 if overload else result["load_exit"] == 0)
            and (rejected > 0) == overload, "unexpected boundary")
    check_windows(reports, case, result["plan"], result["window"])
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


def parse_args(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", required=True, type=Path)
    parser.add_argument("--dev", action="store_true")
    parser.add_argument("--race", action="store_true")
    parser.add_argument("--ordered", action="store_true", help="verify ordered reads: " + ", ".join(ORDERED_CASES))
    parser.add_argument("cases", nargs="+", metavar="CASE", help="default cases: " + ", ".join(CASES))
    args = parser.parse_args(argv)
    allowed = ORDERED_CASES if args.ordered else CASES
    for case in args.cases:
        if case not in allowed:
            parser.error(f"invalid case {case!r}, choose from: {', '.join(allowed)}")
    return args


def main():
    args = parse_args()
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
            profile, n, hz, seconds = ALL_CASES[case]
            plan = argparse.Namespace(clients=n, hz=hz, seconds=seconds, burst=False, window=5)
            with tempfile.TemporaryDirectory(dir=folder) as name:
                tmp = Path(name)
                for f in ("load", "pressure", "roma.test", "janus.test"):
                    (tmp / f).symlink_to(build_dir / f)
                result = exercise(tmp, plan, profile, ordered=args.ordered)
            require(inputs(args.dev) == before and not tmp.exists(), "inputs changed or cleanup failed")
            result.update(vars(plan), case=case, lab=token, head=before["roma"], janus=before["janus"],
                          dev=args.dev, race=args.race, cleanup=True, inputs=before, binaries=binaries)
            with gzip.open(args.out / f"{i:02d}-{case}.json.gz", "xt") as out:
                json.dump(result, out, separators=(",", ":"))
            ok, rejected = validate(result, case, ordered=args.ordered)
            print("MEASURED", i, case, "ok", ok, "rejected", rejected, flush=True)
    print("COMPLETE", token, flush=True)


if __name__ == "__main__":
    main()
