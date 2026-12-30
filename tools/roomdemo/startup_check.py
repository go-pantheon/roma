"""Offline startup configuration error classification and log-protection check.

Runs each formal service binary in a clean temporary environment with invalid
configuration fixtures (zero external network access) and verifies non-zero
exit, exact stage=... classification, empty stdout, and zero leaked secrets,
DSNs, paths, or panic traces.
"""
import argparse
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

ALL_TARGETS = (
    "player",
    "room",
    "settle",
    "broadcaster",
    "gate",
    "account",
    "notice",
)

_LOAD_SENTINEL = "R57-LOAD-SECRET-SENTINEL"
_LOAD_DSN_PASS = "R57-LOAD-DSN-PASS"
_SCAN_SENTINEL = "R57-SCAN-SECRET-SENTINEL"
_REQ_SENTINEL = "R57-REQ-SECRET-SENTINEL"

_CASES = (
    (
        "config_load",
        (
            f'password: "{_LOAD_SENTINEL}"\n'
            f'source: "postgresql://r57user:{_LOAD_DSN_PASS}@127.0.0.1:1/pantheon"\n'
            "broken: [unterminated\n"
        ),
        (_LOAD_SENTINEL, _LOAD_DSN_PASS, "postgresql://", "yaml:"),
    ),
    (
        "config_scan",
        f'data: "{_SCAN_SENTINEL}"\n',
        (_SCAN_SENTINEL, "json:"),
    ),
    (
        "config_required",
        "{}\n",
        (),
    ),
    (
        "config_required",
        f'label:\n  node: "{_REQ_SENTINEL}"\n',
        (_REQ_SENTINEL,),
    ),
)

_STAGE_TOKEN_RE = re.compile(r"(?:^|\s)stage=([a-z0-9_]+)(?=$|\s)")


def _clean_env():
    env = {}
    if "PATH" in os.environ:
        env["PATH"] = os.environ["PATH"]
    return env


def _command_for(target, binary, conf_dir):
    if target == "settle":
        return [str(binary), "-conf", str(conf_dir), "init"], "{}\n"
    return [str(binary), "-conf", str(conf_dir)], None


def _verify_result(target, expected_stage, conf_dir, extra_forbidden, result):
    if result.returncode == 0:
        raise RuntimeError(
            f"{target} ({expected_stage}) exited 0 unexpectedly; "
            f"stdout={result.stdout!r} stderr={result.stderr!r}"
        )
    if result.stdout:
        raise RuntimeError(
            f"{target} ({expected_stage}) wrote unexpected stdout: {result.stdout!r}"
        )
    stderr = result.stderr
    if not stderr or "\r" in stderr or not stderr.endswith("\n"):
        raise RuntimeError(
            f"{target} ({expected_stage}) stderr must be LF-terminated and non-empty: {stderr!r}"
        )
    lines = stderr[:-1].split("\n")
    if len(lines) != 1:
        raise RuntimeError(
            f"{target} ({expected_stage}) stderr must be a single diagnostic line, got {len(lines)}: {lines!r}"
        )
    line = lines[0]
    stages = _STAGE_TOKEN_RE.findall(line)
    if stages != [expected_stage]:
        raise RuntimeError(
            f"{target} ({expected_stage}) stage mismatch: got stages={stages!r} in {line!r}"
        )
    combined = result.stdout + stderr
    forbidden = (
        *extra_forbidden,
        str(conf_dir),
        str(conf_dir.resolve()),
        "config.yaml",
        "panic:",
        "goroutine ",
        "runtime error:",
    )
    for token in forbidden:
        if token and token in combined:
            raise RuntimeError(
                f"{target} ({expected_stage}) leaked forbidden token {token!r} in output: {combined!r}"
            )


def check_directory(startup_dir, targets=ALL_TARGETS, timeout=10):
    startup_dir = Path(startup_dir)
    if not startup_dir.is_dir():
        raise FileNotFoundError(f"startup binary directory does not exist: {startup_dir}")
    selected = tuple(targets)
    if not selected:
        raise ValueError("at least one startup target is required")
    for target in selected:
        if target not in ALL_TARGETS:
            raise ValueError(f"unknown startup target: {target!r}")
        binary = startup_dir / target
        if not binary.is_file() or not os.access(binary, os.X_OK):
            raise FileNotFoundError(f"missing executable startup binary: {binary}")

    env = _clean_env()
    for target in selected:
        binary = startup_dir / target
        for expected_stage, yaml_body, extra_forbidden in _CASES:
            with tempfile.TemporaryDirectory(prefix=f"r57-{target}-") as tmp:
                conf_dir = Path(tmp)
                (conf_dir / "config.yaml").write_text(yaml_body, encoding="utf-8")
                argv, stdin_text = _command_for(target, binary, conf_dir)
                try:
                    result = subprocess.run(
                        argv,
                        input=stdin_text,
                        capture_output=True,
                        text=True,
                        env=env,
                        timeout=timeout,
                        check=False,
                    )
                except subprocess.TimeoutExpired as exc:
                    raise RuntimeError(
                        f"{target} ({expected_stage}) timed out after {timeout}s"
                    ) from exc
                _verify_result(target, expected_stage, conf_dir, extra_forbidden, result)
        print(f"startup ok: {target}")
    print("STARTUP_OK")


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--dir",
        type=Path,
        default=Path(__file__).resolve().parent,
        help="directory containing startup binaries (default: script directory)",
    )
    parser.add_argument(
        "--only",
        help="comma-separated subset of binaries to verify (default: all 7)",
    )
    args = parser.parse_args(argv)
    targets = ALL_TARGETS
    if args.only is not None:
        targets = tuple(item.strip() for item in args.only.split(",") if item.strip())
    check_directory(args.dir, targets=targets)


if __name__ == "__main__":
    main()
