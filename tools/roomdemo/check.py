"""Black-box checks against an unpacked release. No server or client fixtures."""
import argparse
from datetime import datetime
import hashlib
import json
import math
from pathlib import Path
import re
import shutil
import socket
import subprocess
import sys
import tempfile

_RFC3339_TS = (
    r"(?P<date>\d{4}-\d{2}-\d{2})T(?P<hms>\d{2}:\d{2}:\d{2})"
    r"(?:\.(?P<frac>\d{1,9}))?"
    r"(?P<tz>Z|[+-]\d{2}:\d{2})"
)
_LATENCY_SECONDS = r"(?P<latency>[0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?)"

_ADMIN_VERBOSE_LINE_SPECS = (
    (
        "register_gamedata",
        re.compile(rf'^time={_RFC3339_TS} level=INFO msg="Register gamedata admin gRPC service"$'),
    ),
    (
        "register_storage",
        re.compile(rf'^time={_RFC3339_TS} level=INFO msg="Register storage admin gRPC service"$'),
    ),
    (
        "get_item_list",
        re.compile(
            rf'^time={_RFC3339_TS} level=INFO msg="server request" kind=server component=grpc '
            rf'operation=/player\.admin\.gamedata\.v1\.GamedataAdmin/GetItemList code=200 '
            rf'latency={_LATENCY_SECONDS}$'
        ),
    ),
    (
        "add_item",
        re.compile(
            rf'^time={_RFC3339_TS} level=ERROR msg="server request" kind=server component=grpc '
            rf'operation=/player\.admin\.storage\.v1\.StorageAdmin/AddItem code=501 '
            rf'latency={_LATENCY_SECONDS}$'
        ),
    ),
    (
        "server_stopping",
        re.compile(rf'^time={_RFC3339_TS} level=INFO msg="\[gRPC\] server stopping"$'),
    ),
)
_ADMIN_VERBOSE_EXPECTED_SEQUENCE = tuple(name for name, _ in _ADMIN_VERBOSE_LINE_SPECS)

_PLAYER_HTTP_ADMIN_ROUTES = (
    "GET /admin/gamedata/items/list",
    "GET /admin/orders/list",
    "GET /admin/orders/{store}/{trans_id}",
    "GET /admin/users/list",
    "GET /admin/users/{id}",
    "PATCH /admin/orders/{store}/{trans_id}/ack/update",
    "POST /admin/storage/items/add",
)
_PLAYER_START_FAILURE_LINE = "演示失败 · 服务未确认玩家登录"
_PLAYER_JOURNEY_MARKERS = (
    "初建英雄 1",
    "重载英雄 1",
    "礼包 1 容量不足",
    "礼包 1 开包成功",
    "英雄 2 已解锁",
    "开包重载一致",
    "审批后本人 17，成员 82",
    "重连后本人 17，成员 82",
    "房间 72 已保存",
    "初始道具 3 余额 10",
    "超差拒绝后正常心跳成功",
    "重载昵称 Nova17",
    "重载后核对偏移 +30 分钟",
    "调时归零",
    "两次登录均已保存并释放",
)
_PLAYER_JOURNEY_END_LINE = "完成 · 玩家 17 · 第 1 代 · 已保存并释放"
_GUILD_DISABLED_ISOLATION_MARKER = "GUILD_DISABLED_ISOLATION_OK"
_SID_BANNER = "本地权威选服 SID 7 · 错服 SID 1 拒绝与重连落盘演示"
_SID_DONE_LINE = "完成 · 权威选服 SID 7 · 两次独立激活保存与错服 SID 1 零写入核对通过"
_SID_OK_MARKER = "SID_OK 7"
_MULTI_SID_BANNER = "本地多服同号双在线（PANTHEON_SID=1/7）与受控跨服只读演示"
_MULTI_SID_DONE_LINE = "完成 · 多服同号双在线 SID 1/7 · 独立改名、重连冷读与 1→7 受控跨服只读核对通过"
_MULTI_SID_OK_MARKER = "MULTI_SID_OK 1 7"
_CONTRACT_FILES = (
    "docs/client-frames.json",
    "docs/client-frames.md",
    "module/modules.proto",
    "packet/packet.proto",
    "sequence/announcement.proto",
    "sequence/guild.proto",
)
_CONTRACT_DIRS = frozenset({"docs", "module", "packet", "sequence"})
_SHA256_LINE_RE = re.compile(r"^([0-9a-f]{64})  ([^\r\n]+)$")
_STARTUP_TARGETS = (
    "player",
    "room",
    "settle",
    "broadcaster",
    "gate",
    "account",
    "notice",
    "mercury",
)
_PROGRESSION_WARNING_LINE_RE = re.compile(
    r"^升级材料上限不足 hero=(?P<hero>[1-9][0-9]*) from=(?P<from>0|[1-9][0-9]*) "
    r"to=(?P<to>[1-9][0-9]*) item=(?P<item>[1-9][0-9]*) "
    r"need=(?P<need>[1-9][0-9]*) max=(?P<max>0|[1-9][0-9]*)$"
)
_PROGRESSION_SUMMARY_RE = re.compile(r"^PROGRESSION WARNINGS (0|[1-9][0-9]*)$")


class CheckFailure(RuntimeError):
    """Sanitized verification failure without echoing raw child output or paths."""

    def __init__(self, check_name, reason):
        self.check_name = check_name
        self.reason = reason
        super().__init__(f"check failed: {check_name} ({reason})")


def run_subprocess(args, *, cwd, env, timeout=120, input_text=None):
    """Run subprocess capturing raw bytes so CRLF/CR are preserved before checks."""
    kwargs = {"input": input_text.encode("utf-8")} if input_text is not None else {"stdin": subprocess.DEVNULL}
    raw = subprocess.run(args, cwd=cwd, env=env, capture_output=True, timeout=timeout, **kwargs)
    try:
        stdout = (raw.stdout or b"").decode("utf-8")
    except UnicodeDecodeError as exc:
        raise CheckFailure("subprocess", "stdout is not valid utf-8") from exc
    stderr = (raw.stderr or b"").decode("utf-8", errors="replace")
    return subprocess.CompletedProcess(raw.args, raw.returncode, stdout, stderr)


def _expected_pack_load_error_lines(catalog_dir, reason):
    path = Path(catalog_dir)
    return frozenset(
        f"roma-player: 加载游戏数据 {d} 失败：ResourcePack ID=1: {reason}"
        for d in (str(path), str(path.resolve()))
    )


def verify_invalid_pack_direct_stderr(stderr, catalog_dir, reason):
    if not stderr or "\r" in stderr or not stderr.endswith("\n"):
        raise RuntimeError("invalid ResourcePack direct stderr must use LF and end with newline")
    lines = stderr[:-1].split("\n")
    expected = _expected_pack_load_error_lines(catalog_dir, reason)
    if len(lines) != 1 or lines[0] not in expected:
        raise RuntimeError(
            f"invalid ResourcePack direct stderr mismatch: got {lines!r}, "
            f"expected [load error for {reason!r}]"
        )


def verify_invalid_pack_player_stderr(stderr, catalog_dir, reason):
    if not stderr or "\r" in stderr or not stderr.endswith("\n"):
        raise RuntimeError("invalid ResourcePack player stderr must use LF and end with newline")
    lines = stderr[:-1].split("\n")
    expected = _expected_pack_load_error_lines(catalog_dir, reason)
    if len(lines) != 2 or lines[0] not in expected or lines[1] != _PLAYER_START_FAILURE_LINE:
        raise RuntimeError(
            f"invalid ResourcePack player stderr mismatch: got {lines!r}, "
            f"expected [load error for {reason!r}, {_PLAYER_START_FAILURE_LINE!r}]"
        )


def verify_player_http_routes(stdout):
    if not stdout:
        raise RuntimeError("player --routes produced empty stdout")
    if "\r" in stdout or not stdout.endswith("\n"):
        raise RuntimeError("player --routes stdout must use LF line endings and end with newline")
    lines = stdout[:-1].split("\n")
    if len(lines) != len(set(lines)):
        raise RuntimeError(f"player --routes contains duplicate routes: {lines!r}")
    if tuple(lines) != _PLAYER_HTTP_ADMIN_ROUTES:
        expected_set = set(_PLAYER_HTTP_ADMIN_ROUTES)
        actual_set = set(lines)
        missing = sorted(expected_set - actual_set)
        extra = sorted(actual_set - expected_set)
        raise RuntimeError(
            f"player --routes mismatch (missing={missing!r}, extra={extra!r}, "
            f"got={lines!r}, want={list(_PLAYER_HTTP_ADMIN_ROUTES)!r})"
        )


def _valid_rfc3339(match):
    hms = match.group("hms")
    if int(hms[0:2]) > 23 or int(hms[3:5]) > 59 or int(hms[6:8]) > 59:
        return False
    tz_part = match.group("tz")
    if tz_part == "Z":
        tz_norm = "+00:00"
    else:
        tz_h, tz_m = int(tz_part[1:3]), int(tz_part[4:6])
        if tz_h > 23 or tz_m > 59:
            return False
        tz_norm = tz_part
    frac_part = match.group("frac")
    frac_norm = "" if frac_part is None else "." + frac_part[:6].ljust(6, "0")
    try:
        datetime.fromisoformat(f"{match.group('date')}T{hms}{frac_norm}{tz_norm}")
    except ValueError:
        return False
    return True


def verify_admin_verbose_stderr(stderr):
    if not stderr:
        raise RuntimeError("admin --verbose stderr is empty")
    if "\r" in stderr:
        raise RuntimeError("admin --verbose stderr contains unexpected carriage return")
    lines = (stderr[:-1] if stderr.endswith("\n") else stderr).split("\n")
    if not lines:
        raise RuntimeError("admin --verbose stderr is empty")
    matched = []
    for idx, line in enumerate(lines, start=1):
        entry = None
        match = None
        for name, pattern in _ADMIN_VERBOSE_LINE_SPECS:
            candidate = pattern.fullmatch(line)
            if candidate is not None:
                entry = name
                match = candidate
                break
        if entry is None:
            raise RuntimeError(f"admin --verbose stderr line {idx} rejected: unexpected log entry")
        if not _valid_rfc3339(match):
            raise RuntimeError(f"admin --verbose stderr line {idx} rejected: invalid timestamp")
        if "latency" in match.groupdict():
            latency_val = float(match.group("latency"))
            if not math.isfinite(latency_val) or latency_val < 0.0:
                raise RuntimeError(f"admin --verbose stderr line {idx} rejected: invalid latency")
        matched.append(entry)
    if tuple(matched) != _ADMIN_VERBOSE_EXPECTED_SEQUENCE:
        raise RuntimeError(
            f"admin --verbose stderr entries mismatch: got {matched}, "
            f"want {list(_ADMIN_VERBOSE_EXPECTED_SEQUENCE)}"
        )


def verify_notice_schema_cli(schema_bin, invoke):
    if not schema_bin.is_file():
        raise RuntimeError(f"missing packaged binary: {schema_bin.name}")
    argv_marker = "synthetic-argv-dsn-marker"
    for args in (
        (),
        ("--unexpected",),
        ("init", "verify"),
        ("init", "--unexpected"),
        ("verify", "--unexpected"),
        ("init", f"host=/nonexistent dbname=notice_demo user={argv_marker}"),
    ):
        res = invoke(schema_bin, *args, timeout=15)
        if res.returncode == 0 or res.stdout or not res.stderr or "panic:" in res.stderr:
            raise RuntimeError(f"invalid lares-notice-schema arguments accepted {args!r}: {res}")
        if argv_marker in res.stderr or "/nonexistent" in res.stderr:
            raise RuntimeError(f"lares-notice-schema echoed argv DSN marker for {args!r}")

    for mode in ("init", "verify"):
        for empty_input in ("", "   \n"):
            res = invoke(schema_bin, mode, timeout=15, input_text=empty_input)
            if res.returncode == 0 or res.stdout or not res.stderr or "panic:" in res.stderr:
                raise RuntimeError(f"lares-notice-schema {mode} accepted empty stdin: {res}")

    stdin_marker = "synthetic-stdin-dsn-marker"
    for label, bad_stdin in (
        ("multiline", f"host=/nonexistent dbname=notice_demo user={stdin_marker}\nextra\n"),
        ("missing_dbname", f"host=/nonexistent user={stdin_marker}\n"),
    ):
        res = invoke(schema_bin, "verify", timeout=15, input_text=bad_stdin)
        if res.returncode == 0 or res.stdout or not res.stderr or "panic:" in res.stderr:
            raise RuntimeError(f"lares-notice-schema verify accepted {label} stdin: {res}")
        if stdin_marker in res.stderr or "/nonexistent" in res.stderr:
            raise RuntimeError(f"lares-notice-schema echoed stdin marker on {label}")


def verify_registry_cli_output(stdout, stderr, returncode, marker, label):
    if returncode != 0 or "panic:" in stderr:
        raise RuntimeError(f"{label} failed: exit={returncode}")
    if not stdout or "\r" in stdout or not stdout.endswith("\n"):
        raise RuntimeError(f"{label} stdout must use LF line endings and end with newline")
    lines = stdout[:-1].split("\n")
    if lines.count(marker) != 1:
        raise RuntimeError(f"{label} missing standalone marker {marker!r}: {lines!r}")


def verify_registry_cli(binary, marker, invoke):
    if not binary.is_file():
        raise RuntimeError(f"missing packaged binary: {binary.name}")
    res = invoke(binary, timeout=60)
    verify_registry_cli_output(res.stdout, res.stderr, res.returncode, marker, binary.name)


def verify_registry_demo_markers(stdout):
    if not stdout or "\r" in stdout or not stdout.endswith("\n"):
        raise RuntimeError("registry controller demo stdout must use LF line endings and end with newline")
    lines = stdout[:-1].split("\n")
    if lines[-1] != "REGISTRY_OK" or lines.count("REGISTRY_OK") != 1:
        raise RuntimeError(f"registry controller demo missing final standalone REGISTRY_OK: {lines[-3:]!r}")
    if lines.count("MULTI_ENDPOINTS_OK") != 1:
        raise RuntimeError(f"registry controller demo missing standalone MULTI_ENDPOINTS_OK: {lines[-5:]!r}")
    if lines.index("MULTI_ENDPOINTS_OK") >= len(lines) - 1:
        raise RuntimeError("registry controller demo MULTI_ENDPOINTS_OK must appear before REGISTRY_OK")


def verify_player_journey_output(stdout, stderr, returncode):
    if returncode != 0:
        raise CheckFailure("player", "nonzero exit code")
    if "panic:" in stderr or "Traceback" in stderr:
        raise CheckFailure("player", "panic or traceback detected in stderr")
    if not stdout or "\r" in stdout or not stdout.endswith("\n"):
        raise CheckFailure("player", "stdout must use LF line endings and end with newline")
    lines = stdout[:-1].split("\n")
    marker_hits = [line for line in lines if _GUILD_DISABLED_ISOLATION_MARKER in line]
    if marker_hits != [_GUILD_DISABLED_ISOLATION_MARKER]:
        raise CheckFailure("player", "missing, duplicate, or non-standalone GUILD_DISABLED_ISOLATION_OK")
    if stdout.count("连续心跳成功（2 次）") != 2:
        raise CheckFailure("player", "heartbeat before or after reload missing")
    for marker in _PLAYER_JOURNEY_MARKERS:
        if marker not in stdout:
            raise CheckFailure("player", "missing required player journey milestone")
    if stdout.count("完成 · 玩家") != 1 or lines[-1] != _PLAYER_JOURNEY_END_LINE:
        raise CheckFailure("player", "player completion line mismatch")


def verify_player_delivery_output(stdout, stderr, returncode):
    if returncode != 0:
        raise CheckFailure("player_delivery", "nonzero exit code")
    if "panic:" in stderr:
        raise CheckFailure("player_delivery", "panic detected in stderr")
    if not stdout or "\r" in stdout or not stdout.endswith("\n"):
        raise CheckFailure("player_delivery", "stdout must use LF line endings and end with newline")
    lines = stdout[:-1].split("\n")
    if len(lines) < 2:
        raise CheckFailure("player_delivery", "missing required trailing dual markers")
    if lines.count("DELIVERY_DIAG_OK") != 1 or lines.count("DELIVERY_OK") != 1:
        raise CheckFailure("player_delivery", "markers must each appear exactly once")
    if lines[-2] != "DELIVERY_DIAG_OK" or lines[-1] != "DELIVERY_OK":
        raise CheckFailure("player_delivery", "final two lines must be DELIVERY_DIAG_OK then DELIVERY_OK")


def verify_player_delivery(player_bin, invoke):
    if not player_bin.is_file():
        raise CheckFailure("player_delivery", "missing packaged binary")
    res = invoke(player_bin, "--delivery", timeout=120)
    verify_player_delivery_output(res.stdout, res.stderr, res.returncode)
    for extra in (("--unexpected",), ("extra",)):
        bad = invoke(player_bin, "--delivery", *extra, timeout=15)
        if (bad.returncode == 0 or bad.stdout or not bad.stderr or
                "panic:" in bad.stderr or
                "DELIVERY_OK" in bad.stdout or "DELIVERY_DIAG_OK" in bad.stdout):
            raise CheckFailure("player_delivery", "unexpected arguments accepted")


def verify_contract_bundle(package):
    contract_dir = package / "contract"
    if not contract_dir.is_dir() or contract_dir.is_symlink():
        raise CheckFailure("contract", "missing or invalid contract directory")
    contract_root = contract_dir.resolve()
    sums_path = contract_dir / "SHA256SUMS"
    if not sums_path.is_file() or sums_path.is_symlink():
        raise CheckFailure("contract", "missing or invalid SHA256SUMS")
    raw_sums = sums_path.read_bytes()
    if not raw_sums or b"\r" in raw_sums or not raw_sums.endswith(b"\n"):
        raise CheckFailure("contract", "SHA256SUMS must use LF line endings and end with newline")
    try:
        sums_text = raw_sums[:-1].decode("utf-8")
    except UnicodeDecodeError as exc:
        raise CheckFailure("contract", "SHA256SUMS is not valid utf-8") from exc
    if not sums_text:
        raise CheckFailure("contract", "SHA256SUMS is empty")

    entries = []
    seen = set()
    for line in sums_text.split("\n"):
        match = _SHA256_LINE_RE.fullmatch(line)
        if match is None:
            raise CheckFailure("contract", "malformed SHA256SUMS entry")
        digest, rel = match.group(1), match.group(2)
        if rel.startswith("/") or "\\" in rel:
            raise CheckFailure("contract", "unsafe path in SHA256SUMS")
        parts = rel.split("/")
        if any(part in ("", ".", "..") for part in parts):
            raise CheckFailure("contract", "unsafe path segment in SHA256SUMS")
        if rel in seen:
            raise CheckFailure("contract", "duplicate entry in SHA256SUMS")
        seen.add(rel)
        entries.append((digest, rel))

    if [rel for _, rel in entries] != list(_CONTRACT_FILES):
        raise CheckFailure("contract", "SHA256SUMS file list or order mismatch")

    disk_files = set()
    stack = [contract_dir]
    while stack:
        current = stack.pop()
        for child in current.iterdir():
            if child.is_symlink():
                raise CheckFailure("contract", "symlink forbidden in contract directory")
            resolved = child.resolve()
            if not resolved.is_relative_to(contract_root):
                raise CheckFailure("contract", "contract entry escapes contract root")
            rel = child.relative_to(contract_dir).as_posix()
            if child.is_dir():
                if rel not in _CONTRACT_DIRS:
                    raise CheckFailure("contract", "unexpected subdirectory in contract directory")
                stack.append(child)
            elif child.is_file():
                disk_files.add(rel)
            else:
                raise CheckFailure("contract", "unsupported entry type in contract directory")

    expected_disk = set(_CONTRACT_FILES) | {"SHA256SUMS"}
    if disk_files != expected_disk:
        raise CheckFailure("contract", "contract directory files mismatch")

    for expected_digest, rel in entries:
        target = contract_dir / rel
        if not target.is_file() or target.is_symlink():
            raise CheckFailure("contract", "missing or invalid contract file")
        for parent in target.parents:
            if parent == contract_dir:
                break
            if parent.is_symlink():
                raise CheckFailure("contract", "symlink forbidden in contract path")
        if not target.resolve().is_relative_to(contract_root):
            raise CheckFailure("contract", "contract file escapes contract root")
        actual_digest = hashlib.sha256(target.read_bytes()).hexdigest()
        if actual_digest != expected_digest:
            raise CheckFailure("contract", "contract file sha256 mismatch")


def verify_startup_check_output(stdout, stderr, returncode):
    if returncode != 0:
        raise CheckFailure("startup", "nonzero exit code")
    if "panic:" in stderr or "Traceback" in stderr:
        raise CheckFailure("startup", "panic or traceback detected in stderr")
    if not stdout or "\r" in stdout or not stdout.endswith("\n"):
        raise CheckFailure("startup", "stdout must use LF line endings and end with newline")
    lines = stdout[:-1].split("\n")
    expected = tuple(f"startup ok: {target}" for target in _STARTUP_TARGETS) + ("STARTUP_OK",)
    if tuple(lines) != expected:
        raise CheckFailure("startup", "output targets or final STARTUP_OK mismatch")


def verify_startup_check(package, invoke):
    startup_dir = package / "startup"
    if not startup_dir.is_dir() or startup_dir.is_symlink():
        raise CheckFailure("startup", "missing or invalid startup directory")
    script = startup_dir / "check.py"
    if not script.is_file() or script.is_symlink():
        raise CheckFailure("startup", "missing or invalid startup check script")
    for target in _STARTUP_TARGETS:
        binary = startup_dir / target
        if not binary.is_file() or binary.is_symlink():
            raise CheckFailure("startup", "missing or invalid startup binary")
    res = invoke(sys.executable, "-B", script, timeout=120)
    verify_startup_check_output(res.stdout, res.stderr, res.returncode)
    bad = invoke(sys.executable, "-B", script, "--unexpected", timeout=15)
    if (bad.returncode == 0 or bad.stdout or not bad.stderr or
            "Traceback" in bad.stderr or "panic:" in bad.stderr):
        raise CheckFailure("startup", "unexpected arguments accepted")


def verify_guild_health_output(stdout, stderr, returncode):
    if returncode != 0:
        raise CheckFailure("guild_health", "nonzero exit code")
    if "panic:" in stderr or "Traceback" in stderr:
        raise CheckFailure("guild_health", "panic or traceback detected in stderr")
    if not stdout or "\r" in stdout or not stdout.endswith("\n"):
        raise CheckFailure("guild_health", "stdout must use LF line endings and end with newline")
    lines = stdout[:-1].split("\n")
    banner = "本地公会 72 · 专库独立健康、降级隔离与恢复演示"
    done_line = "完成 · 公会 72 · 专库降级隔离、同连接房间保活与恢复核对通过"
    if len(lines) < 3:
        raise CheckFailure("guild_health", "output missing required milestones")
    if (lines[0] != banner or lines.count(banner) != 1 or
            lines[-2] != done_line or lines.count(done_line) != 1 or
            lines[-1] != "GUILD_HEALTH_OK" or lines.count("GUILD_HEALTH_OK") != 1):
        raise CheckFailure("guild_health", "output milestones or final GUILD_HEALTH_OK mismatch")


def verify_guild_health(launcher, package, invoke):
    roma_bin = package / "roma-room"
    janus_bin = package / "janus-room"
    if not roma_bin.is_file() or not janus_bin.is_file():
        raise CheckFailure("guild_health", "missing packaged binary")
    example = package / "service.example.json"
    for flags in (
        ("--room", "72"),
        ("--idle",),
        ("--player",),
        ("--player-idle",),
        ("--unlock",),
        ("--admin",),
        ("--inventory",),
        ("--broadcast",),
        ("--guild",),
        ("--mercury",),
        ("--sid",),
        ("--multi-sid",),
        ("--service", example),
        ("--inspect", example),
    ):
        conflict = invoke(*launcher, "--guild-health", *flags, timeout=15)
        if conflict.returncode != 2 or conflict.stdout or not conflict.stderr:
            raise CheckFailure("guild_health", "conflicting mode accepted")
    res = invoke(*launcher, "--guild-health", timeout=120)
    verify_guild_health_output(res.stdout, res.stderr, res.returncode)
    for bad_args in (
        ("--guild-health",),
        ("--guild-health", "--addr", "192.0.2.1:9100", "--boot", "b"),
        ("--guild-health", "--addr", "127.0.0.1:1", "--boot", "b", "extra"),
    ):
        bad = invoke(janus_bin, *bad_args, timeout=15)
        if (bad.returncode == 0 or bad.stdout or not bad.stderr or
                "panic:" in bad.stderr or "GUILD_HEALTH_OK" in bad.stdout):
            raise CheckFailure("guild_health", "unexpected janus arguments accepted")
    for bad_args in (
        ("--guild-health", "--unexpected"),
        ("--guild-health", "extra"),
        ("--guild-health", "--guild"),
    ):
        bad = invoke(roma_bin, *bad_args, timeout=15)
        if (bad.returncode == 0 or bad.stdout or not bad.stderr or
                "panic:" in bad.stderr or "READY" in bad.stdout or "GUILD_" in bad.stdout):
            raise CheckFailure("guild_health", "unexpected roma arguments accepted")


def verify_mercury_demo_output(stdout, stderr, returncode):
    if returncode != 0:
        raise CheckFailure("mercury", "nonzero exit code")
    if "panic:" in stderr or "Traceback" in stderr:
        raise CheckFailure("mercury", "panic or traceback detected in stderr")
    if not stdout or "\r" in stdout or not stdout.endswith("\n"):
        raise CheckFailure("mercury", "stdout must use LF line endings and end with newline")
    lines = stdout[:-1].split("\n")
    if lines[-1] != "MERCURY_OK" or lines.count("MERCURY_OK") != 1:
        raise CheckFailure("mercury", "missing final standalone MERCURY_OK")


def verify_mercury_demo(launcher, package, invoke):
    roma_bin = package / "roma-room"
    janus_bin = package / "janus-room"
    frames = package / "contract" / "docs" / "client-frames.json"
    if not roma_bin.is_file() or not janus_bin.is_file():
        raise CheckFailure("mercury", "missing packaged binary")
    if not frames.is_file() or frames.is_symlink():
        raise CheckFailure("mercury", "missing or invalid contract client-frames.json")
    example = package / "service.example.json"
    for flags in (
        ("--room", "72"),
        ("--idle",),
        ("--player",),
        ("--player-idle",),
        ("--unlock",),
        ("--admin",),
        ("--inventory",),
        ("--broadcast",),
        ("--guild",),
        ("--guild-health",),
        ("--sid",),
        ("--multi-sid",),
        ("--service", example),
        ("--inspect", example),
    ):
        conflict = invoke(*launcher, "--mercury", *flags, timeout=15)
        if conflict.returncode != 2 or conflict.stdout or not conflict.stderr:
            raise CheckFailure("mercury", "conflicting mode accepted")
    res = invoke(*launcher, "--mercury", timeout=60)
    verify_mercury_demo_output(res.stdout, res.stderr, res.returncode)


def verify_sid_demo_output(stdout, stderr, returncode):
    if returncode != 0:
        raise CheckFailure("sid", "nonzero exit code")
    if "panic:" in stderr or "Traceback" in stderr:
        raise CheckFailure("sid", "panic or traceback detected in stderr")
    if not stdout or "\r" in stdout or not stdout.endswith("\n"):
        raise CheckFailure("sid", "stdout must use LF line endings and end with newline")
    for token_field in ("login_token", "reissued_token"):
        if token_field in stdout or token_field in stderr:
            raise CheckFailure("sid", "sensitive token field leaked in output")
    lines = stdout[:-1].split("\n")
    if len(lines) < 3:
        raise CheckFailure("sid", "output missing required milestones")
    sid_hits = [idx for idx, line in enumerate(lines) if "SID_OK" in line]
    if (
        lines[0] != _SID_BANNER
        or lines.count(_SID_BANNER) != 1
        or lines[-2] != _SID_DONE_LINE
        or lines.count(_SID_DONE_LINE) != 1
        or sid_hits != [len(lines) - 1]
        or lines[-1] != _SID_OK_MARKER
    ):
        raise CheckFailure("sid", "output milestones or final SID_OK 7 mismatch")


def verify_sid_demo(launcher, package, invoke):
    player_bin = package / "roma-player"
    account_bin = package / "lares-account"
    janus_bin = package / "janus-room"
    for binary in (player_bin, account_bin, janus_bin):
        if not binary.is_file() or binary.is_symlink():
            raise CheckFailure("sid", "missing or invalid packaged binary")
    example = package / "service.example.json"
    for flags in (
        ("--room", "72"),
        ("--idle",),
        ("--player",),
        ("--player-idle",),
        ("--unlock",),
        ("--admin",),
        ("--inventory",),
        ("--broadcast",),
        ("--guild",),
        ("--guild-health",),
        ("--mercury",),
        ("--multi-sid",),
        ("--service", example),
        ("--inspect", example),
        ("extra",),
    ):
        conflict = invoke(*launcher, "--sid", *flags, timeout=15)
        if conflict.returncode != 2 or conflict.stdout or not conflict.stderr:
            raise CheckFailure("sid", "conflicting mode accepted")

    res = invoke(*launcher, "--sid", timeout=120)
    verify_sid_demo_output(res.stdout, res.stderr, res.returncode)

    for bad_args in (
        (),
        ("--unexpected",),
        ("--sid", "--unexpected"),
        ("--sid", "extra"),
    ):
        bad = invoke(account_bin, *bad_args, timeout=15)
        if (
            bad.returncode == 0
            or bad.stdout
            or not bad.stderr
            or "panic:" in bad.stderr
            or "login_token" in bad.stdout
            or "reissued_token" in bad.stdout
            or "login_token" in bad.stderr
            or "reissued_token" in bad.stderr
        ):
            raise CheckFailure("sid", "unexpected lares-account arguments accepted")

    stdin_sentinel = "r73badkeymarker1"
    for bad_stdin in (
        "",
        "short\n",
        ("G" * 32) + "\n",
        ("a" * 32) + "\nextra\n",
        ("z" * 16) + stdin_sentinel + "\n",
    ):
        bad = invoke(account_bin, "--sid", timeout=15, input_text=bad_stdin)
        if (
            bad.returncode == 0
            or bad.stdout
            or not bad.stderr
            or "panic:" in bad.stderr
            or stdin_sentinel in bad.stderr
            or "login_token" in bad.stdout
            or "reissued_token" in bad.stdout
        ):
            raise CheckFailure("sid", "invalid lares-account stdin accepted or echoed")

    for bad_args in (
        ("--sid",),
        ("--sid", "--addr", "192.0.2.1:9100", "--boot", "b", "--wrong-addr", "127.0.0.1:2", "--wrong-boot", "b2"),
        ("--sid", "--addr", "127.0.0.1:1", "--boot", "b", "--wrong-addr", "192.0.2.1:9100", "--wrong-boot", "b2"),
        ("--sid", "--addr", "127.0.0.1:1", "--boot", "b", "--wrong-addr", "127.0.0.1:2", "--wrong-boot", "b2", "extra"),
    ):
        bad = invoke(janus_bin, *bad_args, timeout=15)
        if (
            bad.returncode == 0
            or bad.stdout
            or not bad.stderr
            or "panic:" in bad.stderr
            or "SID_OK" in bad.stdout
        ):
            raise CheckFailure("sid", "unexpected janus-room --sid arguments accepted")

    for bad_args in (
        ("--sid-journey", "--unexpected"),
        ("--sid-journey", "extra"),
        ("--sid-journey", "--journey"),
    ):
        bad = invoke(player_bin, *bad_args, timeout=15)
        if (
            bad.returncode == 0
            or bad.stdout
            or not bad.stderr
            or "panic:" in bad.stderr
            or "READY" in bad.stdout
            or "SID_" in bad.stdout
        ):
            raise CheckFailure("sid", "unexpected roma-player --sid-journey arguments accepted")


def verify_multi_sid_demo_output(stdout, stderr, returncode):
    if returncode != 0:
        raise CheckFailure("multi_sid", "nonzero exit code")
    if "panic:" in stderr or "Traceback" in stderr:
        raise CheckFailure("multi_sid", "panic or traceback detected in stderr")
    if not stdout or "\r" in stdout or not stdout.endswith("\n"):
        raise CheckFailure("multi_sid", "stdout must use LF line endings and end with newline")
    for token_field in ("login_token", "reissued_token"):
        if token_field in stdout or token_field in stderr:
            raise CheckFailure("multi_sid", "sensitive token field leaked in output")
    lines = stdout[:-1].split("\n")
    if len(lines) < 3:
        raise CheckFailure("multi_sid", "output missing required milestones")
    multi_hits = [idx for idx, line in enumerate(lines) if "MULTI_SID_OK" in line]
    if (
        lines[0] != _MULTI_SID_BANNER
        or lines.count(_MULTI_SID_BANNER) != 1
        or lines[-2] != _MULTI_SID_DONE_LINE
        or lines.count(_MULTI_SID_DONE_LINE) != 1
        or multi_hits != [len(lines) - 1]
        or lines[-1] != _MULTI_SID_OK_MARKER
    ):
        raise CheckFailure("multi_sid", "output milestones or final MULTI_SID_OK 1 7 mismatch")


def verify_multi_sid_demo(launcher, package, invoke):
    player_bin = package / "roma-player"
    account_bin = package / "lares-account"
    janus_bin = package / "janus-room"
    for binary in (player_bin, account_bin, janus_bin):
        if not binary.is_file() or binary.is_symlink():
            raise CheckFailure("multi_sid", "missing or invalid packaged binary")
    example = package / "service.example.json"
    for flags in (
        ("--room", "72"),
        ("--idle",),
        ("--player",),
        ("--player-idle",),
        ("--unlock",),
        ("--admin",),
        ("--inventory",),
        ("--broadcast",),
        ("--guild",),
        ("--guild-health",),
        ("--mercury",),
        ("--sid",),
        ("--service", example),
        ("--inspect", example),
        ("extra",),
    ):
        conflict = invoke(*launcher, "--multi-sid", *flags, timeout=15)
        if conflict.returncode != 2 or conflict.stdout or not conflict.stderr:
            raise CheckFailure("multi_sid", "conflicting mode accepted")

    res = invoke(*launcher, "--multi-sid", timeout=120)
    verify_multi_sid_demo_output(res.stdout, res.stderr, res.returncode)

    for bad_args in (
        ("--multi-sid", "--unexpected"),
        ("--multi-sid", "extra"),
        ("--multi-sid", "--sid"),
    ):
        bad = invoke(account_bin, *bad_args, timeout=15)
        if (
            bad.returncode == 0
            or bad.stdout
            or not bad.stderr
            or "panic:" in bad.stderr
            or "login_token" in bad.stdout
            or "reissued_token" in bad.stdout
            or "login_token" in bad.stderr
            or "reissued_token" in bad.stderr
        ):
            raise CheckFailure("multi_sid", "unexpected lares-account --multi-sid arguments accepted")

    stdin_sentinel = "r74badkeymarker1"
    for bad_stdin in (
        "",
        "short\n",
        ("G" * 32) + "\n",
        ("a" * 32) + "\nextra\n",
        ("z" * 16) + stdin_sentinel + "\n",
    ):
        bad = invoke(account_bin, "--multi-sid", timeout=15, input_text=bad_stdin)
        if (
            bad.returncode == 0
            or bad.stdout
            or not bad.stderr
            or "panic:" in bad.stderr
            or stdin_sentinel in bad.stderr
            or "login_token" in bad.stdout
            or "reissued_token" in bad.stdout
        ):
            raise CheckFailure("multi_sid", "invalid lares-account --multi-sid stdin accepted or echoed")

    env_key = "a" * 32
    bad_env = invoke(
        account_bin,
        "--multi-sid",
        timeout=15,
        input_text=env_key + "\n",
        extra_env={"PANTHEON_SID": "7"},
    )
    if (
        bad_env.returncode == 0
        or bad_env.stdout
        or not bad_env.stderr
        or "panic:" in bad_env.stderr
        or env_key in bad_env.stderr
        or "login_token" in bad_env.stdout
        or "reissued_token" in bad_env.stdout
    ):
        raise CheckFailure("multi_sid", "lares-account --multi-sid accepted forbidden PANTHEON_SID")

    for bad_args in (
        ("--multi-sid",),
        ("--multi-sid", "--addr", "192.0.2.1:9100", "--boot", "b", "--peer-addr", "127.0.0.1:2", "--peer-boot", "b2"),
        ("--multi-sid", "--addr", "127.0.0.1:1", "--boot", "b", "--peer-addr", "192.0.2.1:9100", "--peer-boot", "b2"),
        ("--multi-sid", "--addr", "127.0.0.1:1", "--boot", "b", "--peer-addr", "127.0.0.1:2", "--peer-boot", "b2", "extra"),
        ("--multi-sid", "--sid", "--addr", "127.0.0.1:1", "--boot", "b", "--peer-addr", "127.0.0.1:2", "--peer-boot", "b2"),
    ):
        bad = invoke(janus_bin, *bad_args, timeout=15)
        if (
            bad.returncode == 0
            or bad.stdout
            or not bad.stderr
            or "panic:" in bad.stderr
            or "MULTI_SID_OK" in bad.stdout
        ):
            raise CheckFailure("multi_sid", "unexpected janus-room --multi-sid arguments accepted")

    for bad_args in (
        ("--multi-sid", "--unexpected"),
        ("--multi-sid", "extra"),
        ("--multi-sid", "--sid-journey"),
        ("--multi-sid", "--journey"),
    ):
        bad = invoke(player_bin, *bad_args, timeout=15)
        if (
            bad.returncode == 0
            or bad.stdout
            or not bad.stderr
            or "panic:" in bad.stderr
            or "READY" in bad.stdout
            or "MULTI_SID_" in bad.stdout
        ):
            raise CheckFailure("multi_sid", "unexpected roma-player --multi-sid arguments accepted")


def verify_player_progression_output(stdout, stderr, returncode):
    if returncode != 0:
        raise CheckFailure("player_progression", "nonzero exit code")
    if "panic:" in stderr:
        raise CheckFailure("player_progression", "panic detected in stderr")
    if not stdout or "\r" in stdout or not stdout.endswith("\n"):
        raise CheckFailure("player_progression", "stdout must use LF line endings and end with newline")
    lines = stdout[:-1].split("\n")
    summary_match = _PROGRESSION_SUMMARY_RE.fullmatch(lines[-1])
    if summary_match is None:
        raise CheckFailure("player_progression", "missing valid final PROGRESSION WARNINGS line")
    count = int(summary_match.group(1))
    warning_lines = lines[:-1]
    if len(warning_lines) != count:
        raise CheckFailure("player_progression", "warning line count mismatch")
    prev_key = None
    for line in warning_lines:
        match = _PROGRESSION_WARNING_LINE_RE.fullmatch(line)
        if match is None:
            raise CheckFailure("player_progression", "malformed progression warning line")
        hero = int(match.group("hero"))
        from_lvl = int(match.group("from"))
        to_lvl = int(match.group("to"))
        item = int(match.group("item"))
        need = int(match.group("need"))
        max_val = int(match.group("max"))
        if from_lvl + 1 != to_lvl:
            raise CheckFailure("player_progression", "invalid progression level transition")
        if need <= max_val:
            raise CheckFailure("player_progression", "progression warning must have need > max")
        key = (hero, to_lvl, item)
        if prev_key is not None:
            if key == prev_key:
                raise CheckFailure("player_progression", "duplicate progression warning key")
            if key < prev_key:
                raise CheckFailure("player_progression", "progression warnings out of order")
        prev_key = key


def verify_player_progression(player_bin, invoke):
    if not player_bin.is_file():
        raise CheckFailure("player_progression", "missing packaged binary")
    res = invoke(player_bin, "--check-progression", timeout=60)
    verify_player_progression_output(res.stdout, res.stderr, res.returncode)
    for extra in (("--unexpected",), ("extra",), ("--admin",)):
        bad = invoke(player_bin, "--check-progression", *extra, timeout=15)
        if (bad.returncode == 0 or bad.stdout or not bad.stderr or
                "panic:" in bad.stderr or "PROGRESSION WARNINGS" in bad.stdout):
            raise CheckFailure("player_progression", "unexpected arguments accepted")


_DOWNLINK_MARKERS = ("DOWNLINK_OK", "DOWNLINK_SLOW_OK", "DOWNLINK_TRANSPORT_OK")
_DOWNLINK_DISCOVERY_MARKER = "DOWNLINK_DISCOVERY_OK"
_ALL_DOWNLINK_MARKERS = (*_DOWNLINK_MARKERS, _DOWNLINK_DISCOVERY_MARKER)
_ALL_BROADCAST_DOWNLINK_MARKERS = (
    "DOWNLINK_SENT",
    "DOWNLINK_PARTIAL",
    "DOWNLINK_SLOW_PARTIAL",
    "DISCOVERY_SENT",
    *_ALL_DOWNLINK_MARKERS,
)


def verify_gate_downlink_output(stdout, stderr, returncode):
    if returncode != 0 or "panic:" in stderr:
        raise RuntimeError(f"janus --downlink failed: exit={returncode}")
    if any(marker in stderr for marker in _ALL_BROADCAST_DOWNLINK_MARKERS):
        raise RuntimeError("janus --downlink stderr unexpectedly contained success marker")
    if not stdout or "\r" in stdout or not stdout.endswith("\n"):
        raise RuntimeError("janus --downlink stdout must use LF line endings and end with newline")
    if _DOWNLINK_DISCOVERY_MARKER in stdout or "DISCOVERY_SENT" in stdout:
        raise RuntimeError("janus --downlink stdout unexpectedly contained discovery marker")
    lines = stdout[:-1].split("\n")
    slow_hits = [idx for idx, line in enumerate(lines) if "DOWNLINK_SLOW_OK" in line]
    if len(slow_hits) != 1 or lines[slow_hits[0]] != "DOWNLINK_SLOW_OK":
        raise RuntimeError(f"janus --downlink missing unique standalone 'DOWNLINK_SLOW_OK': {lines[-5:]!r}")
    transport_hits = [idx for idx, line in enumerate(lines) if "DOWNLINK_TRANSPORT_OK" in line]
    if len(transport_hits) != 1 or lines[transport_hits[0]] != "DOWNLINK_TRANSPORT_OK":
        raise RuntimeError(f"janus --downlink missing unique standalone 'DOWNLINK_TRANSPORT_OK': {lines[-5:]!r}")
    ok_hits = [idx for idx, line in enumerate(lines) if "DOWNLINK_OK" in line]
    if len(ok_hits) != 1 or ok_hits[0] != len(lines) - 1 or lines[-1] != "DOWNLINK_OK":
        raise RuntimeError(f"janus --downlink missing final standalone 'DOWNLINK_OK': {lines[-5:]!r}")
    if not (slow_hits[0] < transport_hits[0] < ok_hits[0]):
        raise RuntimeError(
            "janus --downlink markers must appear in strict order "
            f"'DOWNLINK_SLOW_OK' -> 'DOWNLINK_TRANSPORT_OK' -> 'DOWNLINK_OK': {lines[-5:]!r}"
        )


def verify_gate_downlink(janus_bin, broadcast_bin, invoke):
    if not janus_bin.is_file():
        raise RuntimeError(f"missing packaged binary: {janus_bin.name}")
    if not broadcast_bin.is_file():
        raise RuntimeError(f"missing packaged binary: {broadcast_bin.name}")
    res = invoke(janus_bin, "--downlink", timeout=120)
    verify_gate_downlink_output(res.stdout, res.stderr, res.returncode)
    for extra in (("--unexpected",), ("extra",), ("--room", "72")):
        bad = invoke(janus_bin, "--downlink", *extra, timeout=15)
        bad_combined = (bad.stdout or "") + (bad.stderr or "")
        if (bad.returncode == 0 or bad.stdout or not bad.stderr or
                "panic:" in bad.stderr or
                any(marker in bad_combined for marker in _ALL_BROADCAST_DOWNLINK_MARKERS)):
            raise RuntimeError(f"unexpected janus --downlink arguments accepted {extra!r}: exit={bad.returncode}")
    for bad_args in (
        ("--downlink",),
        ("--downlink", "127.0.0.1:1", "extra"),
        ("--downlink", "192.0.2.1:9100"),
        ("--downlink-partial",),
        ("--downlink-partial", "127.0.0.1:1", "extra"),
        ("--downlink-partial", "192.0.2.1:9100"),
        ("--downlink-slow",),
        ("--downlink-slow", "127.0.0.1:1", "extra"),
        ("--downlink-slow", "192.0.2.1:9100"),
    ):
        bad = invoke(broadcast_bin, *bad_args, timeout=15)
        bad_combined = (bad.stdout or "") + (bad.stderr or "")
        if (bad.returncode == 0 or bad.stdout or not bad.stderr or
                "panic:" in bad.stderr or
                any(marker in bad_combined for marker in _ALL_BROADCAST_DOWNLINK_MARKERS)):
            raise RuntimeError(
                f"unexpected roma-broadcast downlink arguments accepted {bad_args!r}: exit={bad.returncode}"
            )


def verify_gate_downlink_discovery_output(stdout, stderr, returncode):
    if returncode != 0 or "panic:" in stderr:
        raise RuntimeError(f"janus --downlink-discovery failed: exit={returncode}")
    if any(marker in stderr for marker in _ALL_BROADCAST_DOWNLINK_MARKERS):
        raise RuntimeError("janus --downlink-discovery stderr unexpectedly contained success marker")
    if not stdout or "\r" in stdout or not stdout.endswith("\n"):
        raise RuntimeError("janus --downlink-discovery stdout must use LF line endings and end with newline")
    lines = stdout[:-1].split("\n")
    if lines != [_DOWNLINK_DISCOVERY_MARKER]:
        raise RuntimeError(
            f"janus --downlink-discovery stdout must be exact standalone '{_DOWNLINK_DISCOVERY_MARKER}': "
            f"{lines[-5:]!r}"
        )


def verify_gate_downlink_discovery(janus_bin, broadcast_bin, invoke):
    if not janus_bin.is_file():
        raise RuntimeError(f"missing packaged binary: {janus_bin.name}")
    if not broadcast_bin.is_file():
        raise RuntimeError(f"missing packaged binary: {broadcast_bin.name}")
    res = invoke(janus_bin, "--downlink-discovery", timeout=120)
    verify_gate_downlink_discovery_output(res.stdout, res.stderr, res.returncode)
    for bad_args in (
        ("--downlink-discovery", "--unexpected"),
        ("--downlink-discovery", "extra"),
        ("--downlink-discovery", "--downlink-discovery"),
        ("--downlink-discovery", "--downlink"),
        ("--downlink", "--downlink-discovery"),
        ("--downlink-discovery=1",),
        ("--downlink=1",),
        ("--downlink", "--downlink"),
    ):
        bad = invoke(janus_bin, *bad_args, timeout=15)
        bad_combined = (bad.stdout or "") + (bad.stderr or "")
        if (bad.returncode == 0 or bad.stdout or not bad.stderr or
                "panic:" in bad.stderr or
                any(marker in bad_combined for marker in _ALL_BROADCAST_DOWNLINK_MARKERS)):
            raise RuntimeError(
                f"unexpected janus downlink-discovery arguments accepted {bad_args!r}: exit={bad.returncode}"
            )
    for bad_args in (
        ("--downlink-discovery",),
        ("--downlink-discovery", "127.0.0.1:1001", "127.0.0.1:1002"),
        ("--downlink-discovery", "127.0.0.1:1001", "127.0.0.1:1002", "127.0.0.1:1003", "127.0.0.1:1004"),
        ("--downlink-discovery", "127.0.0.1:1001", "127.0.0.1:1001", "127.0.0.1:1003"),
        ("--downlink-discovery", "192.0.2.1:9100", "127.0.0.1:1002", "127.0.0.1:1003"),
        ("--downlink-discovery", "127.0.0.1:0", "127.0.0.1:1002", "127.0.0.1:1003"),
        ("--downlink-discovery", "127.0.0.1:09100", "127.0.0.1:1002", "127.0.0.1:1003"),
        ("--downlink-discovery=127.0.0.1:1001", "127.0.0.1:1002", "127.0.0.1:1003"),
        ("--downlink-discovery", "--downlink-discovery", "127.0.0.1:1001", "127.0.0.1:1002", "127.0.0.1:1003"),
        ("--downlink-discovery", "--downlink", "127.0.0.1:1001", "127.0.0.1:1002", "127.0.0.1:1003"),
        ("--downlink-discovery", "127.0.0.1:1001,127.0.0.1:1002,127.0.0.1:1003"),
    ):
        bad = invoke(broadcast_bin, *bad_args, timeout=15)
        bad_combined = (bad.stdout or "") + (bad.stderr or "")
        if (bad.returncode == 0 or bad.stdout or not bad.stderr or
                "panic:" in bad.stderr or
                any(marker in bad_combined for marker in _ALL_BROADCAST_DOWNLINK_MARKERS)):
            raise RuntimeError(
                f"unexpected roma-broadcast downlink-discovery arguments accepted {bad_args!r}: exit={bad.returncode}"
            )


def verify_janus_help(janus_bin, invoke):
    if not janus_bin.is_file():
        raise RuntimeError(f"missing packaged binary: {janus_bin.name}")
    res = invoke(janus_bin, "--help", timeout=15)
    combined = (res.stdout or "") + (res.stderr or "")
    if res.returncode != 0 or "panic:" in combined or not combined.strip():
        raise RuntimeError(f"janus-room --help failed: exit={res.returncode}")
    for forbidden in (
        "GUILD_OK", "DOWNLINK_OK", "DOWNLINK_SLOW_OK", "DOWNLINK_TRANSPORT_OK",
        "DOWNLINK_DISCOVERY_OK", "DISCOVERY_SENT",
        "SID_OK", "MULTI_SID_OK", "PLAYER OK", "DONE ", "RESUMED ",
    ):
        if forbidden in combined:
            raise RuntimeError(f"janus-room --help unexpectedly emitted {forbidden!r}")


def verify_guild_demo_output(stdout, stderr, returncode):
    if returncode != 0 or "panic:" in stderr:
        raise RuntimeError(f"run.py --guild failed: exit={returncode}")
    if not stdout or "\r" in stdout or not stdout.endswith("\n"):
        raise RuntimeError("run.py --guild stdout must use LF line endings and end with newline")
    lines = stdout[:-1].split("\n")
    if lines[-1] != "GUILD_OK" or lines.count("GUILD_OK") != 1:
        raise RuntimeError(f"run.py --guild missing final standalone 'GUILD_OK': {lines[-5:]!r}")
    trace = stdout
    for marker in (
        "阶段 1（setup）",
        "公会空闲释放版本 3",
        "阶段 2（approve）",
        "公会空闲释放版本 4",
        "阶段 3（restore）",
        "公会空闲释放版本 4",
        "最终保存版本 4",
    ):
        _, found, trace = trace.partition(marker)
        if not found:
            raise RuntimeError(f"run.py --guild missing milestone {marker!r}")


def verify_guild_demo(launcher, package, invoke):
    roma_bin = package / "roma-room"
    janus_bin = package / "janus-room"
    if not roma_bin.is_file():
        raise RuntimeError(f"missing packaged binary: {roma_bin.name}")
    if not janus_bin.is_file():
        raise RuntimeError(f"missing packaged binary: {janus_bin.name}")
    example = package / "service.example.json"
    for flags in (
        ("--room", "72"),
        ("--idle",),
        ("--player",),
        ("--player-idle",),
        ("--unlock",),
        ("--admin",),
        ("--inventory",),
        ("--broadcast",),
        ("--sid",),
        ("--multi-sid",),
        ("--service", example),
        ("--inspect", example),
    ):
        conflict = invoke(*launcher, "--guild", *flags, timeout=15)
        if conflict.returncode != 2 or conflict.stdout:
            raise RuntimeError(f"conflicting guild modes accepted {flags!r}: exit={conflict.returncode}")
    res = invoke(*launcher, "--guild", timeout=180)
    verify_guild_demo_output(res.stdout, res.stderr, res.returncode)
    for bad_args in (
        ("--guild",),
        ("--guild", "unknown", "--addr", "127.0.0.1:1", "--boot", "b"),
        ("--guild", "setup", "--addr", "192.0.2.1:9100", "--boot", "b"),
        ("--guild", "setup", "--addr", "localhost:9100", "--boot", "b"),
        ("--guild", "setup", "--addr", "127.0.0.1:1"),
        ("--guild", "setup", "--addr", "127.0.0.1:1", "--boot", "b", "extra"),
        ("--guild", "setup", "--room", "72", "--addr", "127.0.0.1:1", "--boot", "b"),
    ):
        bad = invoke(janus_bin, *bad_args, timeout=15)
        if (bad.returncode == 0 or bad.stdout or not bad.stderr or
                "panic:" in bad.stderr or "GUILD_OK" in bad.stdout):
            raise RuntimeError(
                f"unexpected janus-room guild arguments accepted {bad_args!r}: exit={bad.returncode}"
            )
    for bad_args in (
        ("--guild", "--unexpected"),
        ("--guild", "extra"),
        ("--guild", "--room", "72"),
        ("--guild", "--idle"),
    ):
        bad = invoke(roma_bin, *bad_args, timeout=15)
        if (bad.returncode == 0 or bad.stdout or not bad.stderr or
                "panic:" in bad.stderr or "READY" in bad.stdout or "GUILD_" in bad.stdout):
            raise RuntimeError(
                f"unexpected roma-room guild arguments accepted {bad_args!r}: exit={bad.returncode}"
            )


_REGISTRY_FILES = (
    "layout.py",
    "registration.py",
    "controller.py",
    "registry_demo.py",
    "network.py",
    "inventory.py",
    "startup_targets.py",
    "startup.py",
    "apps.py",
    "config_check.py",
    "config_bundle.py",
)
_ACCOUNT_TEMPLATE_FILES = ("config.yaml", "registry.yaml", "secret.yaml")
_ACCOUNT_SENSITIVE_KEYS = frozenset({
    "token_key",
    "session_key",
    "platform_key",
    "password",
    "secret",
    "app_secret",
    "source",
})
_ACCOUNT_REQUIRED_PLACEHOLDER_KEYS = frozenset({"token_key", "session_key", "platform_key"})
_ACCOUNT_YAML_KV = re.compile(r"^\s*([A-Za-z0-9_]+)\s*:\s*(.*)$")


def verify_deploy_config_bundle_output(stdout, stderr, returncode):
    if returncode != 0 or "panic:" in stderr or "Traceback" in stderr:
        raise RuntimeError(f"deploy config_bundle failed: exit={returncode}")
    if not stdout or "\r" in stdout or not stdout.endswith("\n"):
        raise RuntimeError("deploy config_bundle stdout must use LF line endings and end with newline")
    lines = stdout[:-1].split("\n")
    if lines[-1] != "BUNDLE_OK" or lines.count("BUNDLE_OK") != 1:
        raise RuntimeError(f"deploy config_bundle missing final standalone 'BUNDLE_OK': {lines[-5:]!r}")


def verify_deploy_config_bundle(package, invoke):
    registry_dir = package / "registry"
    for name in _REGISTRY_FILES:
        path = registry_dir / name
        if not path.is_file() or path.is_symlink():
            raise RuntimeError(f"missing packaged registry file: {name}")
    script = registry_dir / "config_bundle.py"
    res = invoke(sys.executable, "-B", script, timeout=60)
    verify_deploy_config_bundle_output(res.stdout, res.stderr, res.returncode)
    for mode in ("default", "extended"):
        preview = invoke(sys.executable, "-B", script, "--mode", mode, timeout=60)
        if (preview.returncode != 0 or not preview.stdout or not preview.stdout.strip() or
                "\r" in preview.stdout or "Traceback" in preview.stderr or "panic:" in preview.stderr or
                "-----BEGIN " in preview.stdout):
            raise RuntimeError(f"deploy config_bundle --mode {mode} preview failed: exit={preview.returncode}")
    bad = invoke(sys.executable, "-B", script, "--unexpected", timeout=15)
    if (bad.returncode == 0 or "BUNDLE_OK" in bad.stdout or
            not bad.stderr or "Traceback" in bad.stderr or "panic:" in bad.stderr):
        raise RuntimeError(f"unexpected deploy config_bundle arguments accepted: exit={bad.returncode}")


def verify_deploy_config_check_output(stdout, stderr, returncode):
    if returncode != 0 or "panic:" in stderr or "Traceback" in stderr:
        raise RuntimeError(f"deploy config_check failed: exit={returncode}")
    if not stdout or "\r" in stdout or not stdout.endswith("\n"):
        raise RuntimeError("deploy config_check stdout must use LF line endings and end with newline")
    lines = stdout[:-1].split("\n")
    if lines[-1] != "CONFIG_OK" or lines.count("CONFIG_OK") != 1:
        raise RuntimeError(f"deploy config_check missing final standalone 'CONFIG_OK': {lines[-5:]!r}")


def verify_deploy_config_check(package, invoke):
    registry_dir = package / "registry"
    for name in _REGISTRY_FILES:
        path = registry_dir / name
        if not path.is_file() or path.is_symlink():
            raise RuntimeError(f"missing packaged registry file: {name}")
    script = registry_dir / "config_check.py"
    res = invoke(sys.executable, "-B", script, timeout=60)
    verify_deploy_config_check_output(res.stdout, res.stderr, res.returncode)
    bad = invoke(sys.executable, "-B", script, "--unexpected", timeout=15)
    if (bad.returncode == 0 or "CONFIG_OK" in bad.stdout or
            not bad.stderr or "Traceback" in bad.stderr or "panic:" in bad.stderr):
        raise RuntimeError(f"unexpected deploy config_check arguments accepted: exit={bad.returncode}")


def _strip_yaml_scalar(raw):
    value = raw.strip()
    if not value:
        return ""
    if value[0] in ("'", '"') and len(value) >= 2:
        quote = value[0]
        end = value.find(quote, 1)
        if end != -1:
            return value[1:end].strip()
    value = value.split("#", 1)[0].strip()
    return value.strip("'\"")


def _is_template_placeholder(value):
    return "${" in value or "{{" in value or ("<" in value and ">" in value)


def verify_account_templates(package):
    account_dir = package / "account"
    if not account_dir.is_dir():
        raise RuntimeError("missing packaged account template directory")
    if (account_dir / "configs").exists():
        raise RuntimeError("refusing packaged account/configs directory")
    readme = account_dir / "README.md"
    if not readme.is_file() or readme.is_symlink():
        raise RuntimeError("missing packaged account/README.md")
    readme_text = readme.read_text(encoding="utf-8")
    if "-----BEGIN " in readme_text:
        raise RuntimeError("refusing PEM material in account/README.md")
    for token in ("8000", "8100", "9100"):
        if token not in readme_text:
            raise RuntimeError(f"packaged account/README.md missing port alignment {token!r}")

    tmpl_dir = account_dir / "configs.tmpl"
    if not tmpl_dir.is_dir():
        raise RuntimeError("missing packaged account/configs.tmpl directory")
    actual = sorted(p.name for p in tmpl_dir.iterdir())
    if actual != sorted(_ACCOUNT_TEMPLATE_FILES):
        raise RuntimeError(f"unexpected account/configs.tmpl files: got {actual!r}, want {sorted(_ACCOUNT_TEMPLATE_FILES)!r}")
    for name in _ACCOUNT_TEMPLATE_FILES:
        path = tmpl_dir / name
        if not path.is_file() or path.is_symlink():
            raise RuntimeError(f"missing packaged account template: {name}")
        text = path.read_text(encoding="utf-8")
        if "-----BEGIN " in text:
            raise RuntimeError(f"refusing PEM material in account/configs.tmpl/{name}")
        for lineno, line in enumerate(text.splitlines(), start=1):
            stripped = line.strip()
            if not stripped or stripped.startswith("#"):
                continue
            match = _ACCOUNT_YAML_KV.match(line)
            if match is None:
                continue
            key, raw_val = match.group(1), match.group(2)
            if key not in _ACCOUNT_SENSITIVE_KEYS:
                continue
            val = _strip_yaml_scalar(raw_val)
            if key in _ACCOUNT_REQUIRED_PLACEHOLDER_KEYS:
                if not val or not _is_template_placeholder(val):
                    raise RuntimeError(f"account/configs.tmpl/{name}:{lineno} key {key!r} must use a placeholder")
            elif val and not _is_template_placeholder(val):
                raise RuntimeError(f"account/configs.tmpl/{name}:{lineno} key {key!r} has non-placeholder value")

    config_text = (tmpl_dir / "config.yaml").read_text(encoding="utf-8")
    active_config = "\n".join(
        line.split("#", 1)[0] for line in config_text.splitlines() if not line.strip().startswith("#")
    )
    for token in ("health", "8000", "8100", "9100"):
        if token not in active_config:
            raise RuntimeError(f"account/configs.tmpl/config.yaml missing {token!r}")
    for stale in (":8001", ":9001"):
        if stale in active_config:
            raise RuntimeError(f"account/configs.tmpl/config.yaml still contains legacy port {stale!r}")

    example = package / "service.example.json"
    cfg = json.loads(example.read_text(encoding="utf-8"))
    if cfg.get("account_url") != "http://127.0.0.1:8100":
        raise RuntimeError(f"service.example.json account_url not aligned to 8100: {cfg.get('account_url')!r}")


def _run_room_check(launcher, invoke, number):
    result = invoke(*launcher, "--room", str(number))
    trace = result.stdout
    expected = [
        f"用户 17（创建房间）房间 {number}",
        f"用户 82 已申请加入房间 {number}",
        f"用户 82（访客视图）房间 {number}，房主 17，可见成员 []，可见待审 []",
        "ErrUnauthorized",
        f"用户 17（房主查看申请）房间 {number}，房主 17，可见成员 [17]，可见待审 [82]",
        f"用户 17（换连后核对申请）房间 {number}，房主 17，可见成员 [17]，可见待审 [82]",
        "房主 17 批准用户 82",
        f"用户 17（批准后查看）房间 {number}，房主 17，可见成员 [17 82]，可见待审 []",
        f"用户 82（批准后查看）房间 {number}，房主 17，可见成员 [17 82]，可见待审 []",
        "发布探测失败 · 就绪 503 · 原绑定重读成功，转发 1 次",
        "网关整体不可用 · 详情未转发",
        "准入恢复 · 同一连接重读成功",
        "公开发布受限 · 本地模拟目录暂断 · 登记失败 3 次 · 房间操作和重读成功",
        f"完成 · 房间 {number} · 内存快照版本 ",
    ]
    for item in expected:
        _, found, trace = trace.partition(item)
        if result.returncode or not found or result.stdout.count(item) != 1:
            raise RuntimeError(f"missing {item}\n{result.stdout}\n{result.stderr}")
    print("room", number, "OK")


def _run_admin_and_routes_checks(launcher, package, invoke):
    result = invoke(*launcher, "--admin")
    if (result.returncode or "配置中有" not in result.stdout or
            "不支持发放" not in result.stdout or "余额仍为 1" not in result.stdout or
            not result.stdout.endswith("完成 · 管理查询成功 · 未发放道具\n")):
        raise RuntimeError(f"admin check failed: {result}")
    verbose_admin = invoke(*launcher, "--admin", "--verbose")
    if (verbose_admin.returncode or "配置中有" not in verbose_admin.stdout or
            "不支持发放" not in verbose_admin.stdout or "余额仍为 1" not in verbose_admin.stdout or
            not verbose_admin.stdout.endswith("完成 · 管理查询成功 · 未发放道具\n")):
        raise RuntimeError(f"admin --verbose check failed: exit={verbose_admin.returncode}")
    verify_admin_verbose_stderr(verbose_admin.stderr)
    print("admin catalog, refused grant, unchanged balance and sanitized verbose logs OK")

    routes = invoke(package / "roma-player", "--routes")
    if routes.returncode or "panic:" in routes.stderr:
        raise RuntimeError(f"player http routes listing failed: exit={routes.returncode}")
    verify_player_http_routes(routes.stdout)
    bad_routes = invoke(package / "roma-player", "--routes", "--unexpected")
    if bad_routes.returncode == 0 or bad_routes.stdout or not bad_routes.stderr:
        raise RuntimeError(f"unexpected player --routes arguments accepted: {bad_routes}")
    print("player HTTP admin routes closed-set check OK")


def _run_registry_demo_check(package, invoke):
    registry_dir = package / "registry"
    registry_script = registry_dir / "registry_demo.py"
    # Use -B (not -I) so flat sibling imports inside roomdemo/registry resolve cleanly.
    registry = invoke(sys.executable, "-B", registry_script)
    for marker in (
        "正式状态转换与校验均由 controller.py 和 registration.py 执行",
        "两代正常启停与同名重启通过：7 节点（含 broadcaster-0/notice-0）",
        "两代进程身份完全隔离",
        "写前预检拒绝通过：不支持布局/槽位、缺失广播来源名单及公告建表前提均在启动写前阻断",
        "外来标记拒绝通过：外来 pending 标记在预检拒启且原样保留，外来广播投票在注册核验拒绝并阻断清理",
        "错代拒绝通过：排空回执代次不匹配立即中止，0 次清理事务，7 条 pending 完整保留",
        "未排空拒绝通过：在途未归零且 readyz 未关闭时立即中止，0 次清理事务，7 条 pending 完整保留",
        "业务失败拒绝通过：released 完成后业务核账返回未知立即中止，0 次清理事务，7 条 pending 完整保留",
        "清理后丢回复重建阻断通过：单次提交丢回复后持久化意图生效，重建控制器仅允许只读 status 查询，阻断重发与重启",
    ):
        if registry.returncode or marker not in registry.stdout:
            raise RuntimeError(f"registry controller demo missing {marker!r}: {registry}")
    if registry.returncode:
        raise RuntimeError(f"registry controller demo failed: {registry}")
    verify_registry_demo_markers(registry.stdout)
    bad_registry = invoke(sys.executable, "-B", registry_script, "--unexpected")
    if bad_registry.returncode != 2 or bad_registry.stdout or not bad_registry.stderr:
        raise RuntimeError(f"unexpected registry demo arguments accepted: {bad_registry}")
    print("registry controller lifecycle, isolation and refusal checks OK")


def check(package, *, scope="full"):
    with tempfile.TemporaryDirectory() as empty:
        def invoke(*args, timeout=120, input_text=None, extra_env=None):
            child_env = {"HOME": empty, "PATH": empty}
            if extra_env:
                child_env.update(extra_env)
            return run_subprocess(args, cwd=empty, env=child_env,
                                  timeout=timeout, input_text=input_text)

        if scope == "r55":
            verify_deploy_config_bundle(package, invoke)
            print("deploy multi-service config bundle self-check and redacted previews OK")
            verify_deploy_config_check(package, invoke)
            print("deploy dual-secret config self-check OK")
            _run_registry_demo_check(package, invoke)
            print("R55 targeted scope checks OK")
            return

        config = [package / "janus-registration", package / "gateway.example.json", "192.0.2.8", "42"]
        ep = "etcd-a:2379"
        result = invoke(*config, ep, "etcd-b:2379")
        if result.returncode or "健康端点 192.0.2.8:18000 · etcd 地址 2 个" not in result.stdout:
            raise RuntimeError(f"custom gateway registration: {result}")
        bad = invoke(*config, ep, ep)
        if bad.returncode != 1 or bad.stdout or not bad.stderr:
            raise RuntimeError(f"duplicate registry accepted: {bad}")
        print("custom gateway config OK, duplicate registry rejected")

        notice = invoke(package / "lares-notice")
        if (notice.returncode or
                "未就绪时 HTTP 公告查询与 gRPC 管理读均被拒绝" not in notice.stdout or
                "健康探测恢复后 HTTP 公告查询与 gRPC 管理读均成功" not in notice.stdout or
                "公告空表、查询失败与恢复核对通过" not in notice.stdout or
                "日志脱敏核对通过" not in notice.stdout or
                "关闭连接后状态为 drained" not in notice.stdout or
                not notice.stdout.endswith("NOTICE_OK\n")):
            raise RuntimeError(f"lares notice demo failed: {notice}")
        bad_notice = invoke(package / "lares-notice", "--unexpected")
        if bad_notice.returncode == 0 or "NOTICE_OK" in bad_notice.stdout or not bad_notice.stderr:
            raise RuntimeError(f"unexpected notice demo arguments accepted: {bad_notice}")
        print("lares notice admission, log sanitization and drain OK")

        verify_deploy_config_bundle(package, invoke)
        print("deploy multi-service config bundle self-check and redacted previews OK")

        verify_deploy_config_check(package, invoke)
        print("deploy dual-secret config self-check OK")

        verify_account_templates(package)
        print("lares account safe templates, README and service.example.json 8100 alignment OK")

        if scope == "full":
            verify_notice_schema_cli(package / "lares-notice-schema", invoke)
            print("lares notice-schema CLI argument, empty stdin and redaction checks OK")

            verify_registry_cli(package / "roma-registry", "ROMA_REGISTRY_OK", invoke)
            verify_registry_cli(package / "lares-registry", "LARES_REGISTRY_OK", invoke)
            print("roma and lares multi-endpoint registry checks OK")

            verify_contract_bundle(package)
            print("authoritative contract 6-file manifest and SHA256 checks OK")

            verify_startup_check(package, invoke)
            print("startup 8-target classification and Room decoupling checks OK")

        _run_registry_demo_check(package, invoke)
        launcher = [sys.executable, "-I", package / "run.py"]
        example = package / "service.example.json"
        for mode in ("--service", "--inspect"):
            for flags in (("--idle",), ("--player",), ("--player-idle",), ("--room", "72"),
                          ("--unlock",), ("--broadcast",), ("--guild",), ("--guild-health",),
                          ("--mercury",), ("--sid",), ("--multi-sid",), ("--verbose",), ("--admin",),
                          ("--inventory",), ("--service", example), ("--inspect", example)):
                result = invoke(*launcher, mode, example, *flags)
                if result.returncode != 2 or result.stdout:
                    raise RuntimeError(f"conflicting service modes accepted: {result}")
            for path, expected in ((example, "PANTHEON_OWNER_"), ("missing.json", "配置错误")):
                result = invoke(*launcher, mode, path)
                if result.returncode != 1 or result.stdout or expected not in result.stderr:
                    raise RuntimeError(f"unexpected service startup: {result}")
        for command in (launcher, [package / "roma-service"]):
            for flags in (("--inspect",), ("--inspect", " "), ("--inspect", "--service"),
                          ("--inspect", example, example), ("--inspec", example)):
                result = invoke(*command, *flags)
                if result.returncode != 2 or result.stdout:
                    raise RuntimeError(f"invalid inspect arguments accepted: {result}")
        print("service and inspection modes, conflicts, missing config and missing identities OK")

        if scope == "r54":
            _run_admin_and_routes_checks(launcher, package, invoke)
            _run_room_check(launcher, invoke, 72)
            print("R54 targeted scope checks OK")
            return
        for flags in (("--player",), ("--idle",), ("--room", "72"), ("--unlock",)):
            result = invoke(*launcher, "--broadcast", *flags)
            if result.returncode != 2 or result.stdout:
                raise RuntimeError(f"conflicting broadcast modes accepted: {result}")
        for flags in (("--room", "72"), ("--idle",), ("--admin",), ("--unlock",)):
            result = invoke(*launcher, "--inventory", *flags)
            if result.returncode != 2 or result.stdout:
                raise RuntimeError(f"conflicting inventory modes accepted: {result}")
        result = invoke(*launcher, "--inventory")
        if (result.returncode or "纯道具 · 道具 3，礼包 0" not in result.stdout or
                "道具 3 从 10 个开始，20 秒、11+9 秒、19+1 秒重载后均为 12 个" not in result.stdout or
                result.stdout.count("第 21 秒登录，首包道具 3 余额 12") != 2 or
                "第 22 秒登录，首包道具 3 余额 12" not in result.stdout or
                result.stdout.count("第 30 秒登录，首包道具 3 余额 13") != 2 or
                "离线恢复已保存，重载后仍为 13 个" not in result.stdout or
                "满额扣料后第 9 秒为 99，第 10 秒为 100" not in result.stdout or
                "纯礼包 · 道具 3，礼包 2" not in result.stdout or
                "合并奖励 · 道具 6，礼包 4" not in result.stdout or
                "重载后仍为道具 6，礼包 4" not in result.stdout or
                "容量不足未扣包" not in result.stdout or
                not re.search(r"开包命中第[ ]?[123][ ]?组", result.stdout) or
                "开包重载一致" not in result.stdout or
                "单独清空后重载，库存为空" not in result.stdout or
                "重载为 0.99" not in result.stdout or result.stdout.count("余额仍为 99999997") != 2 or
                "请重新登录核对" not in result.stdout or "Add Pack 101 · 成功 · 道具 7，礼包 100" not in result.stdout or
                "Sub Pack 1 · 拒绝 · 道具 7，礼包 0" not in result.stdout or
                "道具 1 余额为 4，礼包 1 余额为 97" not in result.stdout or
                not result.stdout.endswith("完成 · 道具与礼包独立计数 · 重载余额一致\n")):
            raise RuntimeError(f"inventory check failed: {result}")
        print("inventory limits, separate balances and reload OK")

        _run_admin_and_routes_checks(launcher, package, invoke)

        verify_player_progression(package / "roma-player", invoke)
        print("player progression reachability check OK")

        verify_player_delivery(package / "roma-player", invoke)
        print("player settlement delivery dual-marker check OK")
        for _ in range(2):
            result = invoke(*launcher, "--broadcast")
            if (result.returncode or
                    "HTTP 与 gRPC 均拒绝非白名单来源和失权请求" not in result.stdout or
                    "排空期间拒绝新发布，在途广播确认 1 次" not in result.stdout or
                    "广播日志脱敏核对通过" not in result.stdout or
                    "单推从 A 切到 B" not in result.stdout or
                    "单推和全服广播各只发布一次，结果未知" not in result.stdout or
                    "无路由 5 人，未发布" not in result.stdout or
                    "确认 2，拒绝 1，未知 0" not in result.stdout or
                    "服务端保留 Redis 拒绝原因" not in result.stdout or
                    "确认 1，拒绝 0，未知 2" not in result.stdout or
                    not result.stdout.endswith("完成 · 公开多播 · 部分失败未重发\n")):
                raise RuntimeError(f"broadcast failed: {result}")
        # A launcher by itself must never produce a success marker.
        alone = shutil.copy(package / "run.py", empty)
        result = invoke(sys.executable, "-I", alone, "--broadcast")
        if result.returncode != 1 or "完成" in result.stdout:
            raise RuntimeError(f"missing broadcaster accepted: {result}")
        print("broadcast, missing binary and mode conflicts OK")

        verify_gate_downlink(package / "janus-room", package / "roma-broadcast", invoke)
        janus_only = Path(empty) / "janus-only"
        janus_only.mkdir()
        lonely_janus = shutil.copy(package / "janus-room", janus_only / "janus-room")
        missing_sibling = invoke(lonely_janus, "--downlink", timeout=15)
        missing_combined = (missing_sibling.stdout or "") + (missing_sibling.stderr or "")
        if (missing_sibling.returncode == 0 or
                any(marker in missing_combined for marker in _ALL_BROADCAST_DOWNLINK_MARKERS) or
                "panic:" in missing_sibling.stderr or not missing_sibling.stderr):
            raise RuntimeError(f"janus --downlink without sibling roma-broadcast accepted: {missing_sibling}")
        print("dual-gateway direct broadcast downlink, isolation, partial-failure, slow-peer and multi-transport checks OK")

        verify_gate_downlink_discovery(package / "janus-room", package / "roma-broadcast", invoke)
        missing_discovery_sibling = invoke(lonely_janus, "--downlink-discovery", timeout=15)
        missing_discovery_combined = (missing_discovery_sibling.stdout or "") + (missing_discovery_sibling.stderr or "")
        if (missing_discovery_sibling.returncode == 0 or
                missing_discovery_sibling.stdout or
                any(marker in missing_discovery_combined for marker in _ALL_BROADCAST_DOWNLINK_MARKERS) or
                "panic:" in missing_discovery_sibling.stderr or not missing_discovery_sibling.stderr):
            raise RuntimeError(
                f"janus --downlink-discovery without sibling roma-broadcast accepted: {missing_discovery_sibling}"
            )
        print("dual-gateway dynamic discovery broadcast downlink checks OK")

        verify_janus_help(package / "janus-room", invoke)
        print("janus-room --help exit 0 OK")

        verify_guild_demo(launcher, package, invoke)
        missing_guild = invoke(sys.executable, "-I", alone, "--guild", timeout=15)
        if (missing_guild.returncode == 0 or "GUILD_OK" in missing_guild.stdout or
                "完成" in missing_guild.stdout or not missing_guild.stderr):
            raise RuntimeError(f"missing guild binaries accepted: {missing_guild}")
        print("guild cross-server approval, same-ID isolation and cold-recovery checks OK")

        verify_guild_health(launcher, package, invoke)
        missing_guild_health = invoke(sys.executable, "-I", alone, "--guild-health", timeout=15)
        if (missing_guild_health.returncode == 0 or "GUILD_HEALTH_OK" in missing_guild_health.stdout or
                "完成" in missing_guild_health.stdout or not missing_guild_health.stderr):
            raise CheckFailure("guild_health", "missing binaries accepted")
        print("guild dedicated-store health degradation, room keepalive and recovery checks OK")

        verify_mercury_demo(launcher, package, invoke)
        missing_mercury = invoke(sys.executable, "-I", alone, "--mercury", timeout=15)
        if (missing_mercury.returncode == 0 or "MERCURY_OK" in missing_mercury.stdout or
                "完成" in missing_mercury.stdout or not missing_mercury.stderr):
            raise CheckFailure("mercury", "missing binaries accepted")
        print("mercury contract replay, guild interleaving and desync recovery checks OK")

        verify_sid_demo(launcher, package, invoke)
        missing_sid = invoke(sys.executable, "-I", alone, "--sid", timeout=15)
        if (missing_sid.returncode == 0 or "SID_OK" in missing_sid.stdout or
                "完成" in missing_sid.stdout or not missing_sid.stderr):
            raise CheckFailure("sid", "missing binaries accepted")
        print("authoritative server selection (SID 7/1), wrong-server rejection and reconnect checks OK")

        verify_multi_sid_demo(launcher, package, invoke)
        missing_multi_sid = invoke(sys.executable, "-I", alone, "--multi-sid", timeout=15)
        if (missing_multi_sid.returncode == 0 or "MULTI_SID_OK" in missing_multi_sid.stdout or
                "完成" in missing_multi_sid.stdout or not missing_multi_sid.stderr):
            raise CheckFailure("multi_sid", "missing binaries accepted")
        print("multi-server same-UID online (SID 1/7), isolated renames and controlled 1->7 read checks OK")

        for flags in (("--player",), ("--idle",), ("--room", "72")):
            result = invoke(*launcher, "--unlock", *flags)
            if result.returncode != 2 or result.stdout:
                raise RuntimeError(f"conflicting unlock modes accepted: {result}")
        result = invoke(*launcher, "--unlock")
        if (result.returncode or "升级失败，未扣料" not in result.stdout or
                "角色 1 升到 2 级" not in result.stdout or
                not result.stdout.endswith("完成 · 玩家 17 · 角色 2 已解锁 · 重载核对通过\n")):
            raise RuntimeError(f"unlock and reload failed: {result}")
        without_data = shutil.copy(package / "roma-player", empty)
        result = invoke(without_data, "--unlock")
        if result.returncode != 1 or "UNLOCKED" in result.stdout or "panic:" in result.stderr:
            raise RuntimeError(f"unexpected missing catalog behavior: {result}")
        print("unlock, upgrade, reload and missing catalog OK")

        trial = Path(empty) / "trial"
        shutil.copytree(package, trial)
        heroes = trial / "catalog" / "HeroConstant.json"
        for ids in ("99999", "1,1"):
            heroes.write_text('{"ID":1,"Hero":[' + ids + ']}', encoding="utf-8")
            result = invoke(trial / "roma-player", "--journey")
            if (result.returncode != 1 or result.stdout or "HeroConstant" not in result.stderr or
                    ids.split(",")[0] not in result.stderr or "panic:" in result.stderr):
                raise RuntimeError(f"invalid initial hero accepted: {result}")
        shutil.copyfile(package / "catalog" / heroes.name, heroes)
        print("invalid starting heroes rejected before READY, catalog restored")

        levels = trial / "catalog" / "HeroLevel.json"
        data = json.loads(levels.read_text(encoding="utf-8"))
        data[0]["ID"] = 99999
        levels.write_text(json.dumps(data), encoding="utf-8")
        for mode in ("--journey", "--unlock"):
            result = invoke(trial / "roma-player", mode)
            if (result.returncode != 1 or result.stdout or "HeroLevel ID=1" not in result.stderr
                    or "heroID=1" not in result.stderr or "panic" in result.stderr):
                raise RuntimeError(f"missing hero level not rejected before {mode}: {result}")
        shutil.copyfile(package / "catalog" / levels.name, levels)
        result = invoke(sys.executable, "-I", trial / "run.py", "--unlock")
        if result.returncode or "角色 1 升到 2 级" not in result.stdout or "重载核对通过" not in result.stdout:
            raise RuntimeError(f"upgrade after catalog repair failed: {result}")
        print("missing HeroLevel rejected before READY, upgrade and reload after repair OK")

        for table, target_id, extra in (
            ("ResourceItem", 3, {"Name": "Steak Dup", "Max": 11}),
            ("ResourcePack", 1, {"Name": "Woody Treasure Dup"}),
            ("ResourceRadio", 1, {}),
        ):
            target = trial / "catalog" / f"{table}.json"
            original_rows = json.loads(target.read_text(encoding="utf-8"))
            dup = dict(next(row for row in original_rows if row["ID"] == target_id))
            dup.update(extra)
            expected_diag = re.compile(rf"{re.escape(table)} duplicate ID={target_id}(?!\d)")
            try:
                for pos, rows in (("first", [dup] + original_rows), ("last", original_rows + [dup])):
                    target.write_text(json.dumps(rows), encoding="utf-8")
                    for mode in ("--admin", "--inventory", "--journey"):
                        try:
                            result = invoke(trial / "roma-player", mode, timeout=15)
                        except subprocess.TimeoutExpired as exc:
                            raise RuntimeError(f"duplicate {table} ID {target_id} ({pos}) hung on {mode}: {exc}") from exc
                        if (result.returncode == 0 or result.stdout or "READY" in result.stderr or
                                "panic:" in result.stderr or not expected_diag.search(result.stderr)):
                            raise RuntimeError(
                                f"duplicate {table} ID {target_id} ({pos}) not rejected on {mode}: {result}"
                            )
            finally:
                shutil.copyfile(package / "catalog" / target.name, target)

        items_path = trial / "catalog" / "ResourceItem.json"
        single_max11 = json.loads(items_path.read_text(encoding="utf-8"))
        for row in single_max11:
            if row["ID"] == 3:
                row["Max"] = 11
        try:
            items_path.write_text(json.dumps(single_max11), encoding="utf-8")
            result = invoke(trial / "roma-player", "--admin")
            if (result.returncode or "配置中有 5 种道具、1 种礼包" not in result.stdout or
                    "panic:" in result.stderr or not result.stdout.endswith("ADMIN OK\n")):
                raise RuntimeError(f"valid single ResourceItem ID 3 Max=11 rejected: {result}")
        finally:
            shutil.copyfile(package / "catalog" / items_path.name, items_path)

        result = invoke(sys.executable, "-I", trial / "run.py", "--admin")
        if (result.returncode or "配置中有 5 种道具、1 种礼包" not in result.stdout or
                not result.stdout.endswith("完成 · 管理查询成功 · 未发放道具\n")):
            raise RuntimeError(f"admin after resource catalog restore failed: {result}")
        result = invoke(sys.executable, "-I", trial / "run.py", "--inventory")
        if (result.returncode or
                "道具 3 从 10 个开始，20 秒、11+9 秒、19+1 秒重载后均为 12 个" not in result.stdout or
                not result.stdout.endswith("完成 · 道具与礼包独立计数 · 重载余额一致\n")):
            raise RuntimeError(f"inventory after resource catalog restore failed: {result}")
        print("duplicate ResourceItem/ResourcePack/ResourceRadio rejected before READY, control and restored catalog OK")

        pack_diag = re.compile(r"ResourcePack ID=1(?!\d)")
        for fname, field, bad_weights, reason in (
            ("ResourcePack.json", "GroupWeight", [10, 10], "pack group lengths do not match weights"),
            ("ResourceRadio.json", "GroupWeights", [50, 20], "radio 1 group length does not match weights"),
        ):
            target = trial / "catalog" / fname
            rows = json.loads(target.read_text(encoding="utf-8"))
            rows[0][field] = bad_weights
            try:
                target.write_text(json.dumps(rows), encoding="utf-8")
                try:
                    result = invoke(trial / "roma-player", "--journey", timeout=15)
                except subprocess.TimeoutExpired as exc:
                    raise RuntimeError(f"mismatched {fname} {field} hung on --journey: {exc}") from exc
                if (result.returncode == 0 or result.stdout or "READY" in result.stderr or
                        "panic:" in result.stderr or not pack_diag.search(result.stderr) or
                        reason not in result.stderr):
                    raise RuntimeError(f"mismatched {fname} {field} not rejected before READY: {result}")
            finally:
                shutil.copyfile(package / "catalog" / target.name, target)
        print("mismatched ResourcePack/ResourceRadio weights rejected before READY, catalog restored")

        pack_path = trial / "catalog" / "ResourcePack.json"
        original_packs = json.loads(pack_path.read_text(encoding="utf-8"))
        invalid_pack_cases = (
            (
                "empty prize",
                {
                    "Items": {},
                    "Radios": {},
                    "GroupItems": [],
                    "GroupRadios": [],
                    "GroupWeight": [1],
                },
                "prize is empty",
            ),
            (
                "item 3 exceeds max",
                {"Items": {"3": 101}},
                "pack prize for item 3 exceeds max 100",
            ),
        )
        player_banner = "本地玩家 17 · TCP 登录、通信校时与存档重载\n"
        try:
            for label, patch, reason in invalid_pack_cases:
                rows = json.loads(json.dumps(original_packs))
                rows[0].update(patch)
                pack_path.write_text(json.dumps(rows), encoding="utf-8")
                for mode in ("--admin", "--inventory", "--journey"):
                    try:
                        result = invoke(trial / "roma-player", mode, timeout=15)
                    except subprocess.TimeoutExpired as exc:
                        raise RuntimeError(f"invalid ResourcePack ({label}) hung on {mode}: {exc}") from exc
                    if result.returncode == 0 or result.stdout:
                        raise RuntimeError(
                            f"invalid ResourcePack ({label}) not rejected before READY on {mode}: {result}"
                        )
                    verify_invalid_pack_direct_stderr(result.stderr, trial / "catalog", reason)
                try:
                    result = invoke(sys.executable, "-I", trial / "run.py", "--player", timeout=20)
                except subprocess.TimeoutExpired as exc:
                    raise RuntimeError(f"invalid ResourcePack ({label}) hung on run.py --player: {exc}") from exc
                if result.returncode == 0 or result.stdout != player_banner:
                    raise RuntimeError(
                        f"invalid ResourcePack ({label}) not rejected before READY on run.py --player: {result}"
                    )
                verify_invalid_pack_player_stderr(result.stderr, trial / "catalog", reason)

            for label, patch in (
                ("exact max item 3", {"Items": {"3": 100}}),
                (
                    "valid random branch",
                    {
                        "Items": {},
                        "Radios": {},
                        "GroupItems": [{"3": 101}, {}],
                        "GroupRadios": [{}, {"1": 1}],
                        "GroupWeight": [1, 1],
                    },
                ),
            ):
                rows = json.loads(json.dumps(original_packs))
                rows[0].update(patch)
                pack_path.write_text(json.dumps(rows), encoding="utf-8")
                result = invoke(trial / "roma-player", "--admin", timeout=15)
                if (result.returncode or "配置中有 5 种道具、1 种礼包" not in result.stdout or
                        "panic:" in result.stderr or not result.stdout.endswith("ADMIN OK\n")):
                    raise RuntimeError(f"valid ResourcePack control ({label}) rejected: {result}")
        finally:
            shutil.copyfile(package / "catalog" / pack_path.name, pack_path)

        result = invoke(sys.executable, "-I", trial / "run.py", "--admin")
        if (result.returncode or "配置中有 5 种道具、1 种礼包" not in result.stdout or
                not result.stdout.endswith("完成 · 管理查询成功 · 未发放道具\n")):
            raise RuntimeError(f"admin after pack catalog restore failed: {result}")
        result = invoke(sys.executable, "-I", trial / "run.py", "--inventory")
        if (result.returncode or "容量不足未扣包" not in result.stdout or
                not re.search(r"开包命中第[ ]?[123][ ]?组", result.stdout) or
                "开包重载一致" not in result.stdout or
                not result.stdout.endswith("完成 · 道具与礼包独立计数 · 重载余额一致\n")):
            raise RuntimeError(f"inventory after pack catalog restore failed: {result}")
        print("invalid empty/over-max ResourcePack rejected before READY, controls and restored catalog OK")

        for flags in (("--idle",), ("--room", "72")):
            result = invoke(*launcher, "--player", *flags)
            if result.returncode != 2 or result.stdout:
                raise RuntimeError(f"conflicting modes accepted: {result}")
        for root in (trial, package):
            result = invoke(sys.executable, "-I", root / "run.py", "--player")
            verify_player_journey_output(result.stdout, result.stderr, result.returncode)
        for flags in (("--idle",), ("--player",), ("--room", "72"), ("--unlock",), ("--broadcast",)):
            result = invoke(*launcher, "--player-idle", *flags)
            if result.returncode != 2 or result.stdout:
                raise RuntimeError(f"conflicting player idle modes accepted: {result}")
        result = invoke(*launcher, "--player-idle")
        if "当天 3 秒，累计 204 秒" not in result.stdout:
            raise RuntimeError(f"wrong online time after reload: {result}")
        if "超时仍有 1 人未退出" not in result.stdout or "排空完成，未决 1 人" not in result.stdout:
            raise RuntimeError(f"missing player drain report: {result}")
        if (result.returncode or "奖励仅入账一次" not in result.stdout or "短期限连接已超时退出" not in result.stdout or
                "余额为 1" not in result.stdout or
                not result.stdout.endswith("完成 · 玩家 17 · 第 2 代 · 已重载并释放\n")):
            raise RuntimeError(f"idle rebind failed: {result}")
        print("player idle deadline, reactivation and release OK")
        # A successful local activation without any remote bindings must fail.
        result = invoke(package / "roma-player")
        if result.returncode != 1 or "READY " not in result.stdout or "RELEASED" in result.stdout:
            raise RuntimeError(f"missing player bindings were not rejected: {result}")
        print("player reconnect, missing bindings and mode conflicts OK")

        for number in (72, 1, 2**63 - 1, 72):
            _run_room_check(launcher, invoke, number)

        idle = invoke(*launcher, "--idle", "--room", "901")
        steps = [
            "用户 82（批准后查看）房间 901",
            "发布探测失败 · 就绪 503 · 原绑定重读成功，转发 1 次",
            "网关整体不可用 · 详情未转发",
            "准入恢复 · 同一连接重读成功",
            "房间 901 已空闲释放",
            "用户 17（回收后重读）房间 901，房主 17，可见成员 [17 82]，可见待审 []",
            "用户 82（回收后重读）房间 901，房主 17，可见成员 [17 82]，可见待审 []",
            "完成 · 房间 901 · 内存快照版本 ",
        ]
        output = idle.stdout
        for step in steps:
            _, found, output = output.partition(step)
            if idle.returncode or not found or idle.stdout.count(step) != 1:
                raise RuntimeError(f"missing {step}\n{idle.stdout}\n{idle.stderr}")
        versions = re.findall(r"快照版本 ([1-9][0-9]*)", idle.stdout)
        if len(versions) != 2 or versions[0] != versions[1]:
            raise RuntimeError(f"idle version mismatch: {idle.stdout}")
        if idle.stdout.count("创建房间") != 1 or idle.stdout.count("房主 17 批准用户") != 1:
            raise RuntimeError(f"unexpected business replay: {idle.stdout}")
        print("idle reactivation OK")

        for invalid in ("0", "-1", "9223372036854775808", "1.2"):
            result = invoke(*launcher, "--room", invalid)
            if result.returncode != 2 or "完成" in result.stdout:
                raise RuntimeError(f"invalid room accepted: {invalid}")

        # Reserve but never listen. The gateway must fail without a Room service.
        with socket.socket() as unused:
            unused.bind(("127.0.0.1", 0))
            result = invoke(package / "janus-room", "--room", "72", "--boot", "absent",
                            "--addr", "127.0.0.1:" + str(unused.getsockname()[1]))
            if result.returncode != 1 or "DONE" in result.stdout or "Room" not in result.stderr:
                raise RuntimeError(f"unexpected unavailable result: {result}")
        print("invalid IDs and unavailable Room rejected")


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("package", type=Path)
    parser.add_argument("--scope", choices=("full", "r54", "r55"), default="full")
    parsed = parser.parse_args(argv)
    try:
        check(parsed.package.resolve(), scope=parsed.scope)
    except CheckFailure as exc:
        sys.stderr.write(f"roomdemo check failed: {exc.check_name}: {exc.reason}\n")
        return 1
    except subprocess.TimeoutExpired:
        sys.stderr.write("roomdemo check failed: subprocess timed out\n")
        return 1
    except Exception:
        sys.stderr.write("roomdemo check failed: unexpected verification error\n")
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
