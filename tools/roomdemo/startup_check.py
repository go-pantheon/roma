"""Offline startup configuration error classification and log-protection check.

Runs each formal service binary (plus the legacy mercury CLI) in a clean
temporary environment with invalid configuration fixtures (zero external
network access) and verifies non-zero exit, exact stage=... classification,
empty stdout, and zero leaked secrets, DSNs, paths, or panic traces.

For the formal Room binary, also performs a dual-proof offline decoupling check:
1. Binary symbol check: Room must not link gamedata.Load / loadGameData /
   gen/gamedata while Player (positive control) must link gamedata.Load.
2. Runtime entrypoint check: Room preserves -h/--help (-gamedata compatibility),
   argument/mode rejection, and reaches stage=schema_verify (pre-connect UUID
   rejection) with valid single-endpoint etcd config across omitted, valid,
   empty, missing, and broken-prize -gamedata directories.

For the legacy Mercury CLI binary (startup/mercury), verifies -h/--help,
argument/positional rejection, missing/broken/type-mismatched/incomplete
configs, bad catalog (stage=catalog_load before security.Init), and valid
catalog with placeholder invalid secrets (stage=dependency_init) with zero
real credentials or network access.
"""
import argparse
import os
from pathlib import Path
import re
import shutil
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
    "mercury",
)

_LOAD_SENTINEL = "R57-LOAD-SECRET-SENTINEL"
_LOAD_DSN_PASS = "R57-LOAD-DSN-PASS"
_SCAN_SENTINEL = "R57-SCAN-SECRET-SENTINEL"
_REQ_SENTINEL = "R57-REQ-SECRET-SENTINEL"
_ROOM_MONGO_SENTINEL = "R60-ROOM-MONGO-SECRET"
_ROOM_ARG_SENTINEL = "R60-ROOM-ARG-SECRET"
_ROOM_MISSING_SENTINEL = "R60-ROOM-MISSING-GAMEDATA-SECRET"
_ROOM_BAD_PRIZE_SENTINEL = "R60-ROOM-BADPRIZE-GAMEDATA-SECRET"
_MERCURY_ARG_SENTINEL = "R64-MERCURY-ARG-SECRET"
_MERCURY_POS_SENTINEL = "R64-MERCURY-POS-SECRET"
_MERCURY_MISSING_CONF_SENTINEL = "R64-MERCURY-MISSING-CONF-SECRET"
_MERCURY_SCAN_SENTINEL = "R64-MERCURY-SCAN-LABEL-SECRET"
_MERCURY_AES_SENTINEL = "R64-MERCURY-AES-SECRET"
_MERCURY_KEY_SENTINEL = "R64-MERCURY-KEY-SECRET"
_MERCURY_CERT_SENTINEL = "R64-MERCURY-CERT-SECRET"
_MERCURY_MISSING_CAT_SENTINEL = "R64-MERCURY-MISSING-CAT-SECRET"
_MERCURY_BAD_CAT_SENTINEL = "R64-MERCURY-BADPRIZE-CAT-SECRET"

_VALID_MERCURY_CONFIG = (
    'label:\n'
    '  profile: "DEV"\n'
    '  color: "local"\n'
    '  unencrypted: false\n'
    'gate:\n'
    '  addr:\n'
    '    - "127.0.0.1:17001"\n'
    'log:\n'
    '  type: "json"\n'
    '  level: "error"\n'
    'app:\n'
    '  first_uid: 1\n'
    '  server_id: 0\n'
    '  worker_count: 1\n'
    '  login_interval: 1s\n'
    '  heartbeat_interval: 5s\n'
    '  work_min_interval: 1s\n'
    f'account_aes_key: "{_MERCURY_AES_SENTINEL}"\n'
    f'client_cert_private_key: "{_MERCURY_KEY_SENTINEL}"\n'
    f'server_cert: "{_MERCURY_CERT_SENTINEL}"\n'
)

_MERCURY_OVERFLOW_CONFIG = _VALID_MERCURY_CONFIG.replace(
    '  first_uid: 1\n  server_id: 0\n  worker_count: 1\n',
    '  first_uid: 9223372036854775807\n  server_id: 0\n  worker_count: 2\n',
)

_MERCURY_BAD_HB_CONFIG = _VALID_MERCURY_CONFIG.replace(
    '  heartbeat_interval: 5s\n',
    '  heartbeat_interval: 0s\n',
)

_PLAYER_REQUIRED_GAMEDATA_SYMBOL = b"github.com/go-pantheon/roma/gamedata.Load"
_ROOM_FORBIDDEN_GAMEDATA_SYMBOLS = (
    b"github.com/go-pantheon/roma/gamedata.Load",
    b"main.loadGameData",
    b"github.com/go-pantheon/roma/gen/gamedata",
)

_VALID_ROOM_CONFIG = (
    'label:\n'
    '  service: "roma.room.service"\n'
    '  profile: "DEV"\n'
    '  color: "local"\n'
    '  version: "v0.0.1"\n'
    '  node: "room-0"\n'
    '  language: "en"\n'
    'trace:\n'
    '  endpoint: "otel:4318"\n'
    'log:\n'
    '  type: "json"\n'
    '  level: "error"\n'
    'server:\n'
    '  health: "0.0.0.0:8000"\n'
    '  http:\n'
    '    addr: "127.0.0.1:8100"\n'
    '  grpc:\n'
    '    addr: "127.0.0.1:9100"\n'
    'data:\n'
    '  mongo:\n'
    f'    source: "pantheon:{_ROOM_MONGO_SENTINEL}@127.0.0.1:1/pantheon"\n'
    '    database: "pantheon"\n'
    '  redis:\n'
    '    addr: "127.0.0.1:1"\n'
    'etcd:\n'
    '  endpoints:\n'
    '    - "127.0.0.1:2379"\n'
)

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


def _run_binary(target, label, argv, env, timeout, stdin_text=None):
    try:
        return subprocess.run(
            argv,
            input=stdin_text,
            capture_output=True,
            text=True,
            env=env,
            timeout=timeout,
            check=False,
        )
    except subprocess.TimeoutExpired as exc:
        raise RuntimeError(f"{target} ({label}) timed out after {timeout}s") from exc


def _verify_result(target, expected_stage, conf_dir, extra_forbidden, result, expected_code=None):
    if expected_code is None:
        if result.returncode == 0:
            raise RuntimeError(
                f"{target} ({expected_stage}) exited 0 unexpectedly; "
                f"stdout={result.stdout!r} stderr={result.stderr!r}"
            )
    elif result.returncode != expected_code:
        raise RuntimeError(
            f"{target} ({expected_stage}) expected exit {expected_code}, got {result.returncode}; "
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
    forbidden = [
        *extra_forbidden,
        "config.yaml",
        "panic:",
        "goroutine ",
        "runtime error:",
    ]
    if conf_dir is not None:
        forbidden.extend((str(conf_dir), str(conf_dir.resolve())))
    for token in forbidden:
        if token and token in combined:
            raise RuntimeError(
                f"{target} ({expected_stage}) leaked forbidden token {token!r} in output: {combined!r}"
            )


def _verify_room_symbol_decoupling(startup_dir, room_binary):
    player_binary = startup_dir / "player"
    if not player_binary.is_file() or not os.access(player_binary, os.X_OK):
        raise FileNotFoundError(
            f"missing executable player binary required as positive control for room check: {player_binary}"
        )
    player_bytes = player_binary.read_bytes()
    if _PLAYER_REQUIRED_GAMEDATA_SYMBOL not in player_bytes:
        raise RuntimeError(
            "positive control failed: player binary does not contain "
            f"{_PLAYER_REQUIRED_GAMEDATA_SYMBOL.decode('ascii')}"
        )
    room_bytes = room_binary.read_bytes()
    for marker in _ROOM_FORBIDDEN_GAMEDATA_SYMBOLS:
        if marker in room_bytes:
            raise RuntimeError(
                "room binary still links forbidden gamedata symbol "
                f"{marker.decode('ascii')}"
            )


def _verify_room_entrypoint(startup_dir, room_binary, env, timeout):
    _verify_room_symbol_decoupling(startup_dir, room_binary)

    for help_flag in ("-h", "--help"):
        result = _run_binary("room", f"help {help_flag}", [str(room_binary), help_flag], env, timeout)
        if result.returncode != 0:
            raise RuntimeError(
                f"room ({help_flag}) expected exit 0, got {result.returncode}; stderr={result.stderr!r}"
            )
        if result.stdout:
            raise RuntimeError(f"room ({help_flag}) wrote unexpected stdout: {result.stdout!r}")
        for required in ("Usage of room:", "-conf", "-gamedata"):
            if required not in result.stderr:
                raise RuntimeError(
                    f"room ({help_flag}) help missing {required!r}: {result.stderr!r}"
                )

    arg_cases = (
        ("missing_gamedata_value", [str(room_binary), "-gamedata"], ("gamedata",)),
        ("invalid_flag", [str(room_binary), f"-bad={_ROOM_ARG_SENTINEL}"], (_ROOM_ARG_SENTINEL, "bad")),
    )
    for label, argv, extra_forbidden in arg_cases:
        result = _run_binary("room", label, argv, env, timeout)
        _verify_result("room", "arguments", None, extra_forbidden, result, expected_code=2)

    with tempfile.TemporaryDirectory(prefix="r60-room-") as tmp:
        tmp_path = Path(tmp)
        valid_conf = tmp_path / "conf"
        valid_conf.mkdir()
        (valid_conf / "config.yaml").write_text(_VALID_ROOM_CONFIG, encoding="utf-8")

        init_env = dict(env, PANTHEON_SCHEMA_MODE="init")
        init_res = _run_binary(
            "room", "mode_init", [str(room_binary), "-conf", str(valid_conf)], init_env, timeout
        )
        _verify_result(
            "room",
            "mode",
            valid_conf,
            (_ROOM_MONGO_SENTINEL, "127.0.0.1:2379"),
            init_res,
            expected_code=1,
        )

        packaged_catalog = startup_dir.parent / "catalog"
        if packaged_catalog.is_dir():
            valid_gamedata = packaged_catalog
        else:
            valid_gamedata = tmp_path / "valid-catalog"
            valid_gamedata.mkdir()
            (valid_gamedata / "ResourceItem.json").write_text(
                '[{"ID":1,"Max":100}]\n', encoding="utf-8"
            )
            (valid_gamedata / "RechargeProduct.json").write_text(
                '[{"ID":1,"ProductID":101,"Price":100,"Prize":{"1":1}}]\n', encoding="utf-8"
            )

        empty_gamedata = tmp_path / "empty-gamedata"
        empty_gamedata.mkdir()
        missing_gamedata = tmp_path / _ROOM_MISSING_SENTINEL
        bad_prize_gamedata = tmp_path / _ROOM_BAD_PRIZE_SENTINEL
        bad_prize_gamedata.mkdir()
        (bad_prize_gamedata / "RechargeProduct.json").write_text(
            '[{"ID":1,"ProductID":101,"Price":100,"Prize":{}}]\n', encoding="utf-8"
        )

        gamedata_cases = (
            ("omitted_gamedata", [str(room_binary), "-conf", str(valid_conf)], ()),
            (
                "valid_gamedata",
                [str(room_binary), "-conf", str(valid_conf), "-gamedata", str(valid_gamedata)],
                (str(valid_gamedata),),
            ),
            (
                "empty_gamedata",
                [str(room_binary), "-conf", str(valid_conf), "-gamedata", str(empty_gamedata)],
                (str(empty_gamedata),),
            ),
            (
                "missing_gamedata",
                [str(room_binary), "-conf", str(valid_conf), "-gamedata", str(missing_gamedata)],
                (_ROOM_MISSING_SENTINEL, str(missing_gamedata)),
            ),
            (
                "bad_prize_gamedata",
                [str(room_binary), "-conf", str(valid_conf), "-gamedata", str(bad_prize_gamedata)],
                (_ROOM_BAD_PRIZE_SENTINEL, str(bad_prize_gamedata)),
            ),
        )
        for label, argv, extra_forbidden in gamedata_cases:
            res = _run_binary("room", label, argv, env, timeout)
            _verify_result(
                "room",
                "schema_verify",
                valid_conf,
                (_ROOM_MONGO_SENTINEL, "127.0.0.1:2379", *extra_forbidden),
                res,
                expected_code=1,
            )


def _resolve_valid_catalog(startup_dir):
    packaged = startup_dir.parent / "catalog"
    if packaged.is_dir():
        return packaged
    repo_catalog = Path(__file__).resolve().parents[2] / "gen" / "gamedata" / "json"
    if repo_catalog.is_dir():
        return repo_catalog
    raise FileNotFoundError(
        f"missing catalog directory required for mercury startup check: {packaged}"
    )


def _verify_mercury_result(label, expected_stage, result, expected_code):
    if result.returncode != expected_code:
        raise RuntimeError(
            f"mercury ({label}) expected exit {expected_code}, got {result.returncode}"
        )
    if result.stdout:
        raise RuntimeError(
            f"mercury ({label}) wrote unexpected stdout ({len(result.stdout)} bytes)"
        )
    expected_stderr = f"mercury startup failed stage={expected_stage}\n"
    if result.stderr != expected_stderr:
        if not result.stderr:
            reason = "stderr was empty"
        elif "\r" in result.stderr or not result.stderr.endswith("\n"):
            reason = "stderr must be a single LF-terminated fixed line"
        else:
            line_count = len(result.stderr[:-1].split("\n"))
            if line_count != 1:
                reason = f"stderr must be a single fixed line (got {line_count} lines)"
            else:
                reason = f"stderr did not match exact fixed line for stage={expected_stage}"
        raise RuntimeError(f"mercury ({label}) {reason}")


def _verify_mercury_entrypoint(startup_dir, mercury_binary, env, timeout):
    for help_flag in ("-h", "--help"):
        result = _run_binary(
            "mercury", f"help {help_flag}", [str(mercury_binary), help_flag], env, timeout
        )
        if result.returncode != 0:
            raise RuntimeError(
                f"mercury ({help_flag}) expected exit 0, got {result.returncode}"
            )
        if result.stdout:
            raise RuntimeError(
                f"mercury ({help_flag}) wrote unexpected stdout ({len(result.stdout)} bytes)"
            )
        for required in ("Usage of mercury:", "-conf", "-gamedata"):
            if required not in result.stderr:
                raise RuntimeError(
                    f"mercury ({help_flag}) help missing {required!r}"
                )

    arg_cases = (
        ("invalid_flag", [str(mercury_binary), f"-bad={_MERCURY_ARG_SENTINEL}"]),
        ("missing_conf_value", [str(mercury_binary), "-conf"]),
        ("missing_gamedata_value", [str(mercury_binary), "-gamedata"]),
        ("positional_arg", [str(mercury_binary), _MERCURY_POS_SENTINEL]),
    )
    for label, argv in arg_cases:
        result = _run_binary("mercury", label, argv, env, timeout)
        _verify_mercury_result(label, "arguments", result, expected_code=2)

    valid_catalog = _resolve_valid_catalog(startup_dir)

    with tempfile.TemporaryDirectory(prefix="r64-mercury-") as tmp:
        tmp_path = Path(tmp)

        missing_conf = tmp_path / _MERCURY_MISSING_CONF_SENTINEL
        res = _run_binary(
            "mercury",
            "missing_conf",
            [str(mercury_binary), "-conf", str(missing_conf), "-gamedata", str(valid_catalog)],
            env,
            timeout,
        )
        _verify_mercury_result("missing_conf", "config_load", res, expected_code=1)

        config_cases = (
            (
                "config_load",
                (
                    f'password: "{_LOAD_SENTINEL}"\n'
                    f'source: "postgresql://r64user:{_LOAD_DSN_PASS}@127.0.0.1:1/pantheon"\n'
                    "broken: [unterminated\n"
                ),
            ),
            (
                "config_scan",
                f'label: "{_MERCURY_SCAN_SENTINEL}"\n',
            ),
            ("config_required", "{}\n"),
            (
                "config_required",
                f'label:\n  profile: "{_REQ_SENTINEL}"\n',
            ),
            ("config_required", _MERCURY_OVERFLOW_CONFIG),
            ("config_required", _MERCURY_BAD_HB_CONFIG),
        )
        for idx, (expected_stage, yaml_body) in enumerate(config_cases):
            conf_dir = tmp_path / f"conf-{idx}"
            conf_dir.mkdir()
            (conf_dir / "config.yaml").write_text(yaml_body, encoding="utf-8")
            label = f"{expected_stage}_{idx}"
            res = _run_binary(
                "mercury",
                label,
                [str(mercury_binary), "-conf", str(conf_dir), "-gamedata", str(valid_catalog)],
                env,
                timeout,
            )
            _verify_mercury_result(label, expected_stage, res, expected_code=1)

        valid_conf = tmp_path / "valid-conf"
        valid_conf.mkdir()
        (valid_conf / "config.yaml").write_text(_VALID_MERCURY_CONFIG, encoding="utf-8")

        missing_catalog = tmp_path / _MERCURY_MISSING_CAT_SENTINEL
        bad_prize_catalog = tmp_path / _MERCURY_BAD_CAT_SENTINEL
        shutil.copytree(valid_catalog, bad_prize_catalog)
        (bad_prize_catalog / "RechargeProduct.json").write_text(
            '[{"ID":1,"Name":"Gift","ProductID":1,"Price":99,"Prize":{}}]\n',
            encoding="utf-8",
        )

        for label, bad_dir in (
            ("missing_catalog", missing_catalog),
            ("bad_prize_catalog", bad_prize_catalog),
        ):
            res = _run_binary(
                "mercury",
                label,
                [str(mercury_binary), "-conf", str(valid_conf), "-gamedata", str(bad_dir)],
                env,
                timeout,
            )
            _verify_mercury_result(label, "catalog_load", res, expected_code=1)

        res = _run_binary(
            "mercury",
            "valid_catalog_bad_secret",
            [str(mercury_binary), "-conf", str(valid_conf), "-gamedata", str(valid_catalog)],
            env,
            timeout,
        )
        _verify_mercury_result("valid_catalog_bad_secret", "dependency_init", res, expected_code=1)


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
        if target == "mercury":
            _verify_mercury_entrypoint(startup_dir, binary, env, timeout)
            print(f"startup ok: {target}")
            continue
        for expected_stage, yaml_body, extra_forbidden in _CASES:
            with tempfile.TemporaryDirectory(prefix=f"r57-{target}-") as tmp:
                conf_dir = Path(tmp)
                (conf_dir / "config.yaml").write_text(yaml_body, encoding="utf-8")
                argv, stdin_text = _command_for(target, binary, conf_dir)
                result = _run_binary(target, expected_stage, argv, env, timeout, stdin_text=stdin_text)
                _verify_result(target, expected_stage, conf_dir, extra_forbidden, result)
        if target == "room":
            _verify_room_entrypoint(startup_dir, binary, env, timeout)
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
        help="comma-separated subset of binaries to verify (default: all 8)",
    )
    args = parser.parse_args(argv)
    targets = ALL_TARGETS
    if args.only is not None:
        targets = tuple(item.strip() for item in args.only.split(",") if item.strip())
    check_directory(args.dir, targets=targets)


if __name__ == "__main__":
    main()
