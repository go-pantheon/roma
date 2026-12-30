"""默认仅在本机运行。--inspect 登录开发环境查房，--service 会写入房间数据。"""
import argparse
from contextlib import contextmanager
import json
import os
from pathlib import Path
import re
import secrets
import select
import signal
import subprocess
import sys
import tempfile
import threading
import time

HERE = Path(__file__).resolve().parent


_GUILD_PHASES = (
    ("setup", "3", "阶段 1（setup）：同号房间/公会 72 隔离、跨服建会与申请完成"),
    ("approve", "4", "阶段 2（approve）：会长重连离线审批、满员拒绝与幂等复批完成"),
    ("restore", "4", "阶段 3（restore）：空闲释放后冷恢复核对版本 4 与可见性完成"),
)
_GUILD_DISABLED_ISOLATION_MARKER = "GUILD_DISABLED_ISOLATION_OK"
_SID_TARGET = 7
_SID_WRONG = 1
_SID_UID = 1114368
_SID_COLOR = "blue"
_SID_KEY_RE = re.compile(r"^[0-9a-f]{32}$")
_SID_JSON_KEYS = frozenset({"uid", "color", "sid", "login_token", "reissued_token"})
_SID_BANNER = "本地权威选服 SID 7 · 错服 SID 1 拒绝与重连落盘演示"
_SID_DONE_LINE = "完成 · 权威选服 SID 7 · 两次独立激活保存与错服 SID 1 零写入核对通过"
_MULTI_SID_PRIMARY = 1
_MULTI_SID_PEER = 7
_MULTI_SID_BANNER = "本地多服同号双在线（PANTHEON_SID=1/7）与受控跨服只读演示"
_MULTI_SID_DONE_LINE = "完成 · 多服同号双在线 SID 1/7 · 独立改名、重连冷读与 1→7 受控跨服只读核对通过"
_MULTI_SID_OK_MARKER = f"MULTI_SID_OK {_MULTI_SID_PRIMARY} {_MULTI_SID_PEER}"


def room_id(value):
    if not re.fullmatch(r"[0-9]{1,19}", value) or not 0 < int(value) < 2**63:
        raise argparse.ArgumentTypeError("房间号必须为 1 到 9223372036854775807 之间的整数")
    return str(int(value))


def parse_loopback_addr(addr):
    match = re.fullmatch(r"127\.0\.0\.1:([1-9][0-9]{0,4})", addr)
    if not match or int(match.group(1)) > 65535:
        raise RuntimeError(f"服务监听地址必须为本机回环 IPv4 端口：{addr!r}")
    return addr


def parse_ready_line(raw_line):
    try:
        text = raw_line.decode("ascii")
    except UnicodeDecodeError as exc:
        raise RuntimeError("服务启动输出包含非 ASCII 字符") from exc
    if not text.endswith("\n") or "\r" in text:
        raise RuntimeError("服务未确认启动")
    parts = text[:-1].split(" ")
    if len(parts) != 3 or parts[0] != "READY":
        raise RuntimeError("服务未确认启动")
    addr = parse_loopback_addr(parts[1])
    boot = parts[2]
    if not re.fullmatch(r"[\x21-\x7e]+", boot):
        raise RuntimeError("服务启动标识无效")
    return addr, boot


def read_event_line(proc, timeout, stage):
    deadline = time.monotonic() + timeout
    line = bytearray()
    while len(line) < 256 and not line.endswith(b"\n"):
        remaining = deadline - time.monotonic()
        if remaining <= 0 or not select.select([proc.stdout], [], [], remaining)[0]:
            raise TimeoutError(f"等待服务{stage}超时")
        chunk = proc.stdout.read(1)
        if not chunk:
            break
        line.extend(chunk)
    return bytes(line)


def event(room, pattern, timeout, stage):
    deadline = time.monotonic() + timeout
    line = b""
    while len(line) < 256 and not line.endswith(b"\n"):
        remaining = deadline - time.monotonic()
        if remaining <= 0 or not select.select([room.stdout], [], [], remaining)[0]:
            raise TimeoutError(f"等待服务{stage}超时")
        chunk = room.stdout.read(256)
        if not chunk:
            break
        line += chunk
    match = re.fullmatch(pattern + r"\n", line.decode("ascii"))
    if not match or room.poll() is not None:
        raise RuntimeError(f"服务未确认{stage}")
    return match.groups()


def gateway(number, addr, boot, verbose, resume=False):
    cmd = [HERE / "janus-room", "--room", number, "--addr", addr, "--boot", boot]
    if resume:
        cmd.append("--resume")
    marker = "RESUMED" if resume else "DONE"
    run_client(cmd, f"{marker} {number}", verbose, 25)


def _split_strict_lf_lines(raw_stdout):
    if not raw_stdout or b"\r" in raw_stdout or not raw_stdout.endswith(b"\n"):
        return None
    try:
        text = raw_stdout[:-1].decode("utf-8")
    except UnicodeDecodeError:
        return None
    return text.split("\n")


def run_client(cmd, marker, verbose, timeout, *, required_line=None, forbidden_token=None):
    result = subprocess.run(cmd, stdin=subprocess.DEVNULL, capture_output=True, timeout=timeout)
    raw_stdout = result.stdout or b""
    stderr = (result.stderr or b"").decode("utf-8", errors="replace")
    lines = _split_strict_lf_lines(raw_stdout)
    success = result.returncode == 0 and lines is not None and bool(lines) and lines[-1] == marker
    if success and required_line is not None:
        payload = lines[:-1]
        success = [line for line in payload if required_line in line] == [required_line]
    if success and forbidden_token is not None:
        success = forbidden_token.encode("utf-8") not in raw_stdout
    if verbose or not success:
        print(stderr, end="", file=sys.stderr)
    if not success:
        if lines is not None:
            safe = [
                line for line in lines
                if (required_line is None or required_line not in line)
                and (forbidden_token is None or forbidden_token not in line)
            ]
            if safe:
                print("\n".join(safe), file=sys.stderr)
        raise RuntimeError("演示程序未完成流程")
    print("\n".join(lines[:-1]), flush=True)


@contextmanager
def server(cmd):
    with subprocess.Popen(cmd, bufsize=0, stdin=subprocess.PIPE, stdout=subprocess.PIPE) as proc:
        try:
            yield proc
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait()


def run(number, verbose, idle):
    print(f"本地双人房间 {number} · 临时账号签发 · 进程内存储，退出即清空", flush=True)
    cmd = [HERE / "roma-room", "--room", number]
    if idle:
        cmd.append("--idle")
    with server(cmd) as room:
        addr, boot = event(room, r"READY (127\.0\.0\.1:[0-9]{1,5}) (\S+)", 10, "启动")
        gateway(number, addr, boot, verbose)
        if idle:
            print("双方已下线，等待房间空闲回收（约 30 秒）…", flush=True)
            version, = event(room, rf"IDLE {number} 1 ([1-9][0-9]*)", 45, "空闲释放")
            print(f"房间 {number} 已空闲释放 · 第 1 代 · 快照版本 {version}", flush=True)
            gateway(number, addr, boot, verbose, resume=True)
        # EOF requests shutdown. Only Roma judges whether its checkpoint succeeded.
        report, _ = room.communicate(timeout=15)
        saved = re.fullmatch(rf"SAVED {number} ([1-9][0-9]*)\n", report.decode("ascii"))
        if room.returncode or not saved or (idle and saved[1] != version):
            raise RuntimeError("房间服务没有确认最终保存")
        print(f"完成 · 房间 {number} · 内存快照版本 {saved[1]} · 服务已退出")


def run_player(verbose):
    print("本地玩家 17 · TCP 登录、通信校时与存档重载", flush=True)
    with server([HERE / "roma-room", "--room", "72"]) as room, server([HERE / "roma-player", "--journey"]) as player:
        room_addr, room_boot = event(room, r"READY (127\.0\.0\.1:[0-9]{1,5}) (\S+)", 10, "房间启动")
        addr, boot = event(player, r"READY (127\.0\.0\.1:[0-9]{1,5}) (\S+)", 10, "玩家登录")
        run_client([HERE / "janus-room", "--player-journey", "--addr", addr,
                    "--boot", boot, "--room-addr", room_addr, "--room-boot", room_boot],
                   "PLAYER OK", verbose, 32,
                   required_line=_GUILD_DISABLED_ISOLATION_MARKER)
        report, _ = player.communicate(timeout=15)
        if player.returncode or report != b"SAVED 17 2\n":
            raise RuntimeError("玩家服务未确认两次保存和释放")
        saved, _ = room.communicate(timeout=15)
        if room.returncode or not re.fullmatch(rb"SAVED 72 [1-9][0-9]*\n", saved):
            raise RuntimeError("房间 72 未确认保存")
        print("房间 72 已保存，两次登录均已保存并释放。下面使用另一份空存档。")
    print("本地玩家 17 · 加载取消与服务重连 · 进程内存储", flush=True)
    with server([HERE / "roma-player"]) as player:
        addr, boot, activation = event(
            player, r"READY (127\.0\.0\.1:[0-9]{1,5}) (\S+) (\S+)", 10, "玩家加载")
        print("等待连接已超时退出，首个连接完成加载", flush=True)
        run_client([HERE / "janus-player", "--addr", addr, "--boot", boot,
                    "--activation", activation], "REJOINED 17 1", verbose, 12,
                   forbidden_token=_GUILD_DISABLED_ISOLATION_MARKER)
        report, _ = player.communicate(timeout=15)
        if player.returncode or report != b"RELEASED 17 1\n":
            raise RuntimeError("玩家服务未确认同一代重连和最终释放")
        print("完成 · 玩家 17 · 第 1 代 · 已保存并释放")


def run_guild_phase(janus_bin, phase, addr, boot, verbose, timeout):
    cmd = [janus_bin, "--guild", phase, "--addr", addr, "--boot", boot]
    result = subprocess.run(cmd, stdin=subprocess.DEVNULL, capture_output=True,
                            encoding="utf-8", timeout=timeout)
    stdout = result.stdout or ""
    stderr = result.stderr or ""
    valid_lf = bool(stdout) and "\r" not in stdout and stdout.endswith("\n")
    lines = stdout[:-1].split("\n") if valid_lf else stdout.splitlines()
    success = (
        result.returncode == 0
        and "panic:" not in stderr
        and valid_lf
        and bool(lines)
        and lines[-1] == "GUILD_OK"
        and lines.count("GUILD_OK") == 1
    )
    if verbose or not success:
        print(stderr, end="", file=sys.stderr)
    if not success:
        safe_lines = [line for line in lines if "GUILD_OK" not in line]
        if safe_lines:
            print("\n".join(safe_lines), file=sys.stderr)
        raise RuntimeError(f"网关公会阶段 {phase} 未完成")
    if lines[:-1]:
        print("\n".join(lines[:-1]), flush=True)


def run_guild(verbose, root=HERE, ready_timeout=15, phase_timeout=30,
              idle_timeout=45, shutdown_timeout=15):
    roma_bin = Path(root) / "roma-room"
    janus_bin = Path(root) / "janus-room"
    if not roma_bin.is_file():
        raise FileNotFoundError(f"缺少可执行文件：{roma_bin.name}")
    if not janus_bin.is_file():
        raise FileNotFoundError(f"缺少可执行文件：{janus_bin.name}")
    print("本地公会 72 · 同号房间隔离 · 跨服申请、离线审批与空闲回收重载", flush=True)
    with server([roma_bin, "--guild"]) as roma:
        raw_ready = read_event_line(roma, ready_timeout, "启动")
        if roma.poll() is not None:
            raise RuntimeError("服务未确认启动")
        addr, boot = parse_ready_line(raw_ready)
        for phase, want_idle, summary in _GUILD_PHASES:
            run_guild_phase(janus_bin, phase, addr, boot, verbose, phase_timeout)
            raw_idle = read_event_line(roma, idle_timeout, f"公会阶段 {phase} 空闲释放")
            expected_idle = f"GUILD_IDLE {want_idle}\n".encode("ascii")
            if roma.poll() is not None or raw_idle != expected_idle:
                raise RuntimeError(f"服务未确认公会空闲释放（期望 GUILD_IDLE {want_idle}）")
            print(f"{summary} · 公会空闲释放版本 {want_idle}", flush=True)
        report, _ = roma.communicate(timeout=shutdown_timeout)
        if roma.returncode != 0 or report != b"GUILD_SAVED 4\n":
            raise RuntimeError("服务未确认公会最终保存")
    print("完成 · 公会 72 · 同号房间隔离、跨服审批与冷恢复核对通过 · 最终保存版本 4", flush=True)
    print("GUILD_OK", flush=True)


def _read_bounded_line(stream, deadline, stage, max_bytes=4096):
    line = bytearray()
    while len(line) < max_bytes and not line.endswith(b"\n"):
        remaining = deadline - time.monotonic()
        if remaining <= 0 or not select.select([stream], [], [], remaining)[0]:
            raise TimeoutError(f"等待{stage}超时")
        chunk = stream.read(1)
        if not chunk:
            break
        line.extend(chunk)
    return bytes(line)


def _read_janus_until_control(janus, expected, forbidden, timeout, stage):
    deadline = time.monotonic() + timeout
    info_lines = []
    while True:
        raw = _read_bounded_line(janus.stdout, deadline, stage)
        if not raw:
            raise RuntimeError(f"网关在{stage}前提前退出")
        if b"\r" in raw or not raw.endswith(b"\n"):
            raise RuntimeError(f"网关{stage}输出格式无效")
        text = raw[:-1].decode("utf-8")
        if text == expected:
            return info_lines
        if text in forbidden or text == "GUILD_HEALTH_OK":
            raise RuntimeError(f"网关控制顺序错误：期望 {expected}，实际 {text!r}")
        info_lines.append(text)


def _read_stderr_file(fh):
    fh.seek(0)
    return fh.read().decode("utf-8", errors="replace")


@contextmanager
def _managed_proc(cmd, stderr_file):
    with subprocess.Popen(
        cmd,
        bufsize=0,
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=stderr_file,
    ) as proc:
        try:
            yield proc
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait()


def run_guild_health(verbose, root=HERE, ready_timeout=15, step_timeout=20, shutdown_timeout=15):
    roma_bin = Path(root) / "roma-room"
    janus_bin = Path(root) / "janus-room"
    if not roma_bin.is_file():
        raise FileNotFoundError(f"缺少可执行文件：{roma_bin.name}")
    if not janus_bin.is_file():
        raise FileNotFoundError(f"缺少可执行文件：{janus_bin.name}")
    print("本地公会 72 · 专库独立健康、降级隔离与恢复演示", flush=True)
    with tempfile.TemporaryFile() as roma_err_f, tempfile.TemporaryFile() as janus_err_f:
        succeeded = False
        try:
            with _managed_proc([roma_bin, "--guild-health"], roma_err_f) as roma:
                raw_ready = read_event_line(roma, ready_timeout, "启动")
                if roma.poll() is not None:
                    raise RuntimeError("服务未确认启动")
                addr, boot = parse_ready_line(raw_ready)
                with _managed_proc([janus_bin, "--guild-health", "--addr", addr, "--boot", boot], janus_err_f) as janus:
                    for line in _read_janus_until_control(
                        janus, "PROBE_DOWN", {"PROBE_UP", "GUILD_GATE_OK"}, step_timeout, "网关 PROBE_DOWN"
                    ):
                        if line:
                            print(line, flush=True)
                    roma.stdin.write(b"PROBE_DOWN\n")
                    roma.stdin.flush()

                    raw_degraded = read_event_line(roma, step_timeout, "专库降级收敛")
                    if roma.poll() is not None or raw_degraded != b"DEGRADED\n":
                        raise RuntimeError("服务未确认专库降级（期望 DEGRADED）")
                    janus.stdin.write(b"DEGRADED\n")
                    janus.stdin.flush()

                    for line in _read_janus_until_control(
                        janus, "PROBE_UP", {"PROBE_DOWN", "GUILD_GATE_OK"}, step_timeout, "网关 PROBE_UP"
                    ):
                        if line:
                            print(line, flush=True)
                    roma.stdin.write(b"PROBE_UP\n")
                    roma.stdin.flush()

                    raw_recovered = read_event_line(roma, step_timeout, "专库恢复收敛")
                    if roma.poll() is not None or raw_recovered != b"RECOVERED\n":
                        raise RuntimeError("服务未确认专库恢复（期望 RECOVERED）")
                    janus.stdin.write(b"RECOVERED\n")
                    janus.stdin.flush()
                    janus.stdin.close()

                    deadline = time.monotonic() + step_timeout
                    tail_lines = []
                    while True:
                        raw = _read_bounded_line(janus.stdout, deadline, "网关完成")
                        if not raw:
                            break
                        if b"\r" in raw or not raw.endswith(b"\n"):
                            raise RuntimeError("网关结束输出格式无效")
                        text = raw[:-1].decode("utf-8")
                        if text in ("PROBE_DOWN", "PROBE_UP", "GUILD_HEALTH_OK"):
                            raise RuntimeError(f"网关输出了意外控制行：{text!r}")
                        tail_lines.append(text)
                    janus.wait(timeout=shutdown_timeout)
                    janus_stderr = _read_stderr_file(janus_err_f)
                    if (
                        janus.returncode != 0
                        or "panic:" in janus_stderr
                        or not tail_lines
                        or tail_lines[-1] != "GUILD_GATE_OK"
                        or tail_lines.count("GUILD_GATE_OK") != 1
                    ):
                        raise RuntimeError("网关未确认公会健康降级恢复流程（期望末行 GUILD_GATE_OK）")
                    for line in tail_lines[:-1]:
                        if line:
                            print(line, flush=True)

                report, _ = roma.communicate(timeout=shutdown_timeout)
                roma_stderr = _read_stderr_file(roma_err_f)
                if (
                    roma.returncode != 0
                    or "panic:" in roma_stderr
                    or b"\r" in report
                    or report != b"GUILD_ROOM_OK\n"
                ):
                    raise RuntimeError("服务未确认排空退出（期望末行 GUILD_ROOM_OK）")
                succeeded = True
        finally:
            roma_stderr = _read_stderr_file(roma_err_f)
            janus_stderr = _read_stderr_file(janus_err_f)
            if verbose or not succeeded:
                if roma_stderr:
                    print(roma_stderr, end="", file=sys.stderr)
                if janus_stderr:
                    print(janus_stderr, end="", file=sys.stderr)
    print("完成 · 公会 72 · 专库降级隔离、同连接房间保活与恢复核对通过", flush=True)
    print("GUILD_HEALTH_OK", flush=True)


def run_mercury(verbose, root=HERE, timeout=30):
    root = Path(root)
    janus_bin = root / "janus-room"
    roma_bin = root / "roma-room"
    frames_path = root / "contract" / "docs" / "client-frames.json"
    if not janus_bin.is_file():
        raise FileNotFoundError(f"缺少可执行文件：{janus_bin.name}")
    if not roma_bin.is_file():
        raise FileNotFoundError(f"缺少可执行文件：{roma_bin.name}")
    if not frames_path.is_file() or frames_path.is_symlink():
        raise FileNotFoundError(f"缺少权威报文样例：{frames_path.relative_to(root)}")
    frames_raw = frames_path.read_bytes()

    janus_res = subprocess.run(
        [janus_bin, "--client-frames"],
        input=frames_raw,
        capture_output=True,
        timeout=timeout,
    )
    janus_stderr = (janus_res.stderr or b"").decode("utf-8", errors="replace")
    try:
        janus_stdout = (janus_res.stdout or b"").decode("ascii")
    except UnicodeDecodeError as exc:
        if verbose or janus_stderr:
            print(janus_stderr, end="", file=sys.stderr)
        raise RuntimeError("网关契约校验输出包含非 ASCII 字符") from exc

    valid_janus_lf = bool(janus_stdout) and "\r" not in janus_stdout and janus_stdout.endswith("\n")
    janus_lines = janus_stdout[:-1].split("\n") if valid_janus_lf else []
    janus_ok = (
        janus_res.returncode == 0
        and "panic:" not in janus_stderr
        and len(janus_lines) == 3
        and janus_lines[2] == "CLIENT_FRAMES_OK"
        and all(re.fullmatch(r"(?:[0-9a-f]{2})+", line) for line in janus_lines[:2])
        and janus_lines[0] != janus_lines[1]
    )
    if verbose or not janus_ok:
        if janus_stderr:
            print(janus_stderr, end="", file=sys.stderr)
    if not janus_ok:
        raise RuntimeError("网关未确认权威报文样例校验（期望两行小写十六进制公告与 CLIENT_FRAMES_OK）")

    forwarded = f"{janus_lines[0]}\n{janus_lines[1]}\n".encode("ascii")
    roma_res = subprocess.run(
        [roma_bin, "--mercury"],
        input=forwarded,
        capture_output=True,
        timeout=timeout,
    )
    roma_stderr = (roma_res.stderr or b"").decode("utf-8", errors="replace")
    roma_stdout = (roma_res.stdout or b"").decode("utf-8", errors="replace")
    valid_roma_lf = bool(roma_stdout) and "\r" not in roma_stdout and roma_stdout.endswith("\n")
    roma_lines = roma_stdout[:-1].split("\n") if valid_roma_lf else roma_stdout.splitlines()
    roma_ok = (
        roma_res.returncode == 0
        and "panic:" not in roma_stderr
        and valid_roma_lf
        and bool(roma_lines)
        and roma_lines[-1] == "MERCURY_OK"
        and roma_lines.count("MERCURY_OK") == 1
    )
    if verbose or not roma_ok:
        if roma_stderr:
            print(roma_stderr, end="", file=sys.stderr)
    if not roma_ok:
        safe_lines = [line for line in roma_lines if "MERCURY_OK" not in line]
        if safe_lines:
            print("\n".join(safe_lines), file=sys.stderr)
        raise RuntimeError("Mercury 客户端演示未确认完成（期望末行 MERCURY_OK）")
    if roma_lines[:-1]:
        print("\n".join(roma_lines[:-1]), flush=True)
    print("MERCURY_OK", flush=True)


def _reject_duplicate_json_keys(pairs):
    obj = {}
    for key, val in pairs:
        if key in obj:
            raise ValueError("duplicate JSON key")
        obj[key] = val
    return obj


def _contains_secret(data, secret_values):
    if not data or not secret_values:
        return False
    if isinstance(data, bytes):
        for secret in secret_values:
            if secret and secret.encode("utf-8") in data:
                return True
        return False
    for secret in secret_values:
        if secret and secret in data:
            return True
    return False


def _emit_sid_stage(verbose, stage, status):
    if verbose:
        print(f"sid stage={stage} {status}", file=sys.stderr, flush=True)


def _emit_multi_sid_stage(verbose, stage, status):
    if verbose:
        print(f"multi-sid stage={stage} {status}", file=sys.stderr, flush=True)


def _clean_multi_sid_env(**overrides):
    env = dict(os.environ)
    for key in (
        "PANTHEON_SID",
        "PANTHEON_MULTI_SID",
        "PANTHEON_PROFILE_SOURCES",
        "PANTHEON_PROFILE_TARGETS",
    ):
        env.pop(key, None)
    env.update(overrides)
    return env


def _read_remaining_stdout(stream, deadline, stage, max_bytes=65536):
    buf = bytearray()
    while True:
        remaining = deadline - time.monotonic()
        if remaining <= 0 or not select.select([stream], [], [], remaining)[0]:
            raise TimeoutError(f"等待{stage}超时")
        chunk = stream.read(4096)
        if not chunk:
            break
        if len(buf) + len(chunk) > max_bytes:
            raise RuntimeError(f"{stage}超出最大输出限制")
        buf.extend(chunk)
    return bytes(buf)


class _ManagedMemoryProc:
    """Child process with bounded in-memory stderr drain (never writes temp files)."""

    def __init__(self, cmd, *, env=None, max_stderr_bytes=262144):
        self._cmd = cmd
        self._env = env
        self._max_stderr_bytes = max_stderr_bytes
        self.proc = None
        self._stderr_buf = bytearray()
        self._stderr_thread = None

    def _collect_stderr(self):
        stream = self.proc.stderr
        while True:
            try:
                chunk = stream.read(4096)
            except (OSError, ValueError):
                break
            if not chunk:
                break
            remaining = self._max_stderr_bytes - len(self._stderr_buf)
            if remaining > 0:
                self._stderr_buf.extend(chunk[:remaining])

    def __enter__(self):
        self.proc = subprocess.Popen(
            self._cmd,
            bufsize=0,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=self._env,
        )
        self._stderr_thread = threading.Thread(target=self._collect_stderr, daemon=True)
        self._stderr_thread.start()
        return self

    def drain_stderr(self, timeout=1.0):
        if self._stderr_thread is not None:
            self._stderr_thread.join(timeout=timeout)
        return self._stderr_buf.decode("utf-8", errors="replace")

    def __exit__(self, exc_type, exc, tb):
        try:
            if self.proc is not None and self.proc.poll() is None:
                self.proc.kill()
                self.proc.wait()
        finally:
            if self._stderr_thread is not None:
                self._stderr_thread.join(timeout=1.0)
            if self.proc is not None:
                for stream in (self.proc.stdin, self.proc.stdout, self.proc.stderr):
                    if stream is not None:
                        try:
                            stream.close()
                        except OSError:
                            pass
        return False


def _parse_sid_account_line(json_line, expected_sid):
    try:
        doc = json.loads(json_line, object_pairs_hook=_reject_duplicate_json_keys)
    except (json.JSONDecodeError, ValueError):
        raise RuntimeError("stage=account_parse 账号服务输出 JSON 格式无效") from None
    if not isinstance(doc, dict) or set(doc.keys()) != _SID_JSON_KEYS:
        raise RuntimeError("stage=account_parse 账号服务输出 JSON 字段不匹配")
    if type(doc["uid"]) is not int or doc["uid"] != _SID_UID:
        raise RuntimeError("stage=account_parse 账号服务返回的 UID 不符合预期")
    if doc["color"] != _SID_COLOR:
        raise RuntimeError("stage=account_parse 账号服务返回的 color 不符合预期")
    if type(doc["sid"]) is not int or doc["sid"] != expected_sid:
        raise RuntimeError("stage=account_parse 账号服务返回的 sid 不符合预期")
    tokens = []
    for field in ("login_token", "reissued_token"):
        tok = doc[field]
        if not isinstance(tok, str) or not tok.strip() or "\r" in tok or "\n" in tok:
            raise RuntimeError("stage=account_parse 账号服务返回的票据字段无效")
        tokens.append(tok)
    return tokens[0], tokens[1]


def parse_sid_account_json(raw_stdout):
    if not raw_stdout or b"\r" in raw_stdout or not raw_stdout.endswith(b"\n"):
        raise RuntimeError("stage=account_parse 账号服务输出必须为单行 LF 结尾 JSON")
    if raw_stdout.count(b"\n") != 1:
        raise RuntimeError("stage=account_parse 账号服务输出包含多余行")
    try:
        json_line = raw_stdout[:-1].decode("utf-8")
    except UnicodeDecodeError:
        raise RuntimeError("stage=account_parse 账号服务输出不是合法 UTF-8") from None
    login_token, reissued_token = _parse_sid_account_line(json_line, _SID_TARGET)
    return json_line, login_token, reissued_token


def parse_multi_sid_account_json(raw_stdout):
    if not raw_stdout or b"\r" in raw_stdout or not raw_stdout.endswith(b"\n"):
        raise RuntimeError("stage=account_parse 账号服务输出必须为两行 LF 结尾 JSON")
    if raw_stdout.count(b"\n") != 2:
        raise RuntimeError("stage=account_parse 账号服务输出行数不符合预期")
    try:
        text = raw_stdout[:-1].decode("utf-8")
    except UnicodeDecodeError:
        raise RuntimeError("stage=account_parse 账号服务输出不是合法 UTF-8") from None
    line1, line7 = text.split("\n")
    login1, reissued1 = _parse_sid_account_line(line1, _MULTI_SID_PRIMARY)
    login7, reissued7 = _parse_sid_account_line(line7, _MULTI_SID_PEER)
    return (line1, line7), (login1, reissued1, login7, reissued7)


def _finish_sid_player(managed, expected_marker, forbidden_markers, secret_values, shutdown_timeout, label, stage):
    proc = managed.proc
    try:
        proc.stdin.write(b"STOP\n")
        proc.stdin.flush()
        proc.stdin.close()
    except BrokenPipeError:
        pass
    deadline = time.monotonic() + shutdown_timeout
    try:
        raw_out = _read_remaining_stdout(proc.stdout, deadline, f"{label}退出")
    except TimeoutError:
        raise TimeoutError(f"stage={stage} 等待{label}退出超时") from None
    except RuntimeError:
        raise RuntimeError(f"stage={stage} {label}退出输出超出限制") from None
    remaining = max(0.05, deadline - time.monotonic())
    try:
        proc.wait(timeout=remaining)
    except subprocess.TimeoutExpired:
        raise TimeoutError(f"stage={stage} 等待{label}退出超时") from None
    stderr_text = managed.drain_stderr()
    if (
        _contains_secret(raw_out, secret_values)
        or _contains_secret(stderr_text, secret_values)
        or b"login_token" in raw_out
        or b"reissued_token" in raw_out
    ):
        raise RuntimeError(f"stage={stage} {label}输出包含敏感凭据")
    lines = _split_strict_lf_lines(raw_out)
    marker_prefix = expected_marker.split(" ", 1)[0]
    ok = (
        proc.returncode == 0
        and "panic:" not in stderr_text
        and lines is not None
        and bool(lines)
        and lines[-1] == expected_marker
        and sum(1 for line in lines if marker_prefix in line) == 1
        and all(tok not in line for line in lines for tok in forbidden_markers)
    )
    if not ok:
        raise RuntimeError(f"stage={stage} {label}未确认结束状态（期望末行 {expected_marker}）")
    return lines[:-1]


def run_sid(verbose, root=HERE, ready_timeout=15, account_timeout=20,
            janus_timeout=45, shutdown_timeout=15):
    root = Path(root)
    player_bin = root / "roma-player"
    account_bin = root / "lares-account"
    janus_bin = root / "janus-room"
    for binary in (player_bin, account_bin, janus_bin):
        if not binary.is_file() or binary.is_symlink():
            raise FileNotFoundError(f"stage=binaries 缺少可执行文件：{binary.name}")

    aes_key = secrets.token_hex(16)
    if not _SID_KEY_RE.fullmatch(aes_key):
        raise RuntimeError("stage=init 内部密钥生成异常")
    secret_values = [aes_key]

    env_sid7 = dict(os.environ, PANTHEON_SID=str(_SID_TARGET))
    env_sid1 = dict(os.environ, PANTHEON_SID=str(_SID_WRONG))
    print(_SID_BANNER, flush=True)

    succeeded = False
    stage = "player7_ready"
    with (
        _ManagedMemoryProc([player_bin, "--sid-journey"], env=env_sid7) as player7,
        _ManagedMemoryProc([player_bin, "--sid-journey"], env=env_sid1) as player1,
    ):
        try:
            stage = "player7_ready"
            try:
                raw_ready7 = read_event_line(player7.proc, ready_timeout, "7 服玩家启动")
            except TimeoutError:
                raise TimeoutError("stage=player7_ready 等待 7 服玩家启动超时") from None
            if player7.proc.poll() is not None:
                raise RuntimeError("stage=player7_ready 7 服玩家服务未确认启动")
            try:
                addr7, boot7 = parse_ready_line(raw_ready7)
            except RuntimeError:
                raise RuntimeError("stage=player7_ready 7 服玩家启动输出无效") from None
            _emit_sid_stage(verbose, stage, "ok")

            stage = "player1_ready"
            try:
                raw_ready1 = read_event_line(player1.proc, ready_timeout, "1 服玩家启动")
            except TimeoutError:
                raise TimeoutError("stage=player1_ready 等待 1 服玩家启动超时") from None
            if player1.proc.poll() is not None:
                raise RuntimeError("stage=player1_ready 1 服玩家服务未确认启动")
            try:
                addr1, boot1 = parse_ready_line(raw_ready1)
            except RuntimeError:
                raise RuntimeError("stage=player1_ready 1 服玩家启动输出无效") from None
            if addr7 == addr1:
                raise RuntimeError("stage=player1_ready 7 服与 1 服监听地址冲突")
            _emit_sid_stage(verbose, stage, "ok")

            stage = "account_issue"
            try:
                account_res = subprocess.run(
                    [account_bin, "--sid"],
                    input=(aes_key + "\n").encode("ascii"),
                    capture_output=True,
                    env=env_sid7,
                    timeout=account_timeout,
                )
            except subprocess.TimeoutExpired:
                raise TimeoutError("stage=account_issue 等待账号服务签发权威选服票据超时") from None

            account_stderr = (account_res.stderr or b"").decode("utf-8", errors="replace")
            if _contains_secret(account_stderr, secret_values):
                raise RuntimeError("stage=account_issue 账号服务错误输出包含敏感凭据")
            if account_res.returncode != 0 or "panic:" in account_stderr:
                raise RuntimeError("stage=account_issue 账号服务未完成权威选服票据签发")

            stage = "account_parse"
            raw_account_stdout = account_res.stdout or b""
            json_line, login_token, reissued_token = parse_sid_account_json(raw_account_stdout)
            secret_values.extend((json_line, login_token, reissued_token))
            if _contains_secret(account_stderr, secret_values):
                raise RuntimeError("stage=account_parse 账号服务错误输出包含敏感凭据")
            _emit_sid_stage(verbose, "account_issue", "ok")

            stage = "janus_sid"
            janus_stdin = (aes_key + "\n").encode("ascii") + raw_account_stdout
            try:
                janus_res = subprocess.run(
                    [
                        janus_bin,
                        "--sid",
                        "--addr", addr7,
                        "--boot", boot7,
                        "--wrong-addr", addr1,
                        "--wrong-boot", boot1,
                    ],
                    input=janus_stdin,
                    capture_output=True,
                    env=env_sid7,
                    timeout=janus_timeout,
                )
            except subprocess.TimeoutExpired:
                raise TimeoutError("stage=janus_sid 等待网关权威选服演示超时") from None

            janus_stderr = (janus_res.stderr or b"").decode("utf-8", errors="replace")
            raw_janus_stdout = janus_res.stdout or b""
            if (
                _contains_secret(raw_janus_stdout, secret_values)
                or _contains_secret(janus_stderr, secret_values)
                or b"login_token" in raw_janus_stdout
                or b"reissued_token" in raw_janus_stdout
            ):
                raise RuntimeError("stage=janus_sid 网关输出包含敏感凭据")

            janus_lines = _split_strict_lf_lines(raw_janus_stdout)
            janus_ok = (
                janus_res.returncode == 0
                and "panic:" not in janus_stderr
                and janus_lines is not None
                and bool(janus_lines)
                and janus_lines[-1] == f"SID_OK {_SID_TARGET}"
                and sum(1 for line in janus_lines if "SID_OK" in line) == 1
            )
            if not janus_ok:
                raise RuntimeError("stage=janus_sid 网关权威选服演示未确认完成（期望末行 SID_OK 7）")
            _emit_sid_stage(verbose, stage, "ok")

            stage = "player7_stop"
            p7_lines = _finish_sid_player(
                player7,
                f"SID_SAVED {_SID_TARGET}",
                ("SID_REJECTED", "SID_OK"),
                secret_values,
                shutdown_timeout,
                "7 服玩家服务",
                stage,
            )
            _emit_sid_stage(verbose, stage, "ok")

            stage = "player1_stop"
            p1_lines = _finish_sid_player(
                player1,
                f"SID_REJECTED {_SID_WRONG}",
                ("SID_SAVED", "SID_OK"),
                secret_values,
                shutdown_timeout,
                "1 服玩家服务",
                stage,
            )
            _emit_sid_stage(verbose, stage, "ok")

            for line in (*janus_lines[:-1], *p7_lines, *p1_lines):
                if line:
                    print(line, flush=True)
            succeeded = True
        finally:
            for managed in (player7, player1):
                if managed.proc is not None and managed.proc.poll() is None:
                    managed.proc.kill()
                    managed.proc.wait()
            for managed in (player7, player1):
                managed.drain_stderr()
            if not succeeded:
                _emit_sid_stage(verbose, stage, "failed")

    print(_SID_DONE_LINE, flush=True)
    print(f"SID_OK {_SID_TARGET}", flush=True)


def run_multi_sid(verbose, root=HERE, ready_timeout=15, account_timeout=20,
                  janus_timeout=60, shutdown_timeout=15):
    root = Path(root)
    player_bin = root / "roma-player"
    account_bin = root / "lares-account"
    janus_bin = root / "janus-room"
    for binary in (player_bin, account_bin, janus_bin):
        if not binary.is_file() or binary.is_symlink():
            raise FileNotFoundError(f"stage=binaries 缺少可执行文件：{binary.name}")

    aes_key = secrets.token_hex(16)
    if not _SID_KEY_RE.fullmatch(aes_key):
        raise RuntimeError("stage=init 内部密钥生成异常")
    secret_values = [aes_key]

    env_player1 = _clean_multi_sid_env(
        PANTHEON_MULTI_SID="1",
        PANTHEON_SID=str(_MULTI_SID_PRIMARY),
    )
    env_player7 = _clean_multi_sid_env(
        PANTHEON_MULTI_SID="1",
        PANTHEON_SID=str(_MULTI_SID_PEER),
        PANTHEON_PROFILE_SOURCES=str(_MULTI_SID_PRIMARY),
    )
    env_account = _clean_multi_sid_env()
    env_janus = _clean_multi_sid_env(PANTHEON_MULTI_SID="1")
    print(_MULTI_SID_BANNER, flush=True)

    succeeded = False
    stage = "player1_ready"
    with (
        _ManagedMemoryProc([player_bin, "--multi-sid"], env=env_player1) as player1,
        _ManagedMemoryProc([player_bin, "--multi-sid"], env=env_player7) as player7,
    ):
        try:
            stage = "player1_ready"
            try:
                raw_ready1 = read_event_line(player1.proc, ready_timeout, "1 服玩家启动")
            except TimeoutError:
                raise TimeoutError("stage=player1_ready 等待 1 服玩家启动超时") from None
            if player1.proc.poll() is not None:
                raise RuntimeError("stage=player1_ready 1 服玩家服务未确认启动")
            try:
                addr1, boot1 = parse_ready_line(raw_ready1)
            except RuntimeError:
                raise RuntimeError("stage=player1_ready 1 服玩家启动输出无效") from None
            _emit_multi_sid_stage(verbose, stage, "ok")

            stage = "player7_ready"
            try:
                raw_ready7 = read_event_line(player7.proc, ready_timeout, "7 服玩家启动")
            except TimeoutError:
                raise TimeoutError("stage=player7_ready 等待 7 服玩家启动超时") from None
            if player7.proc.poll() is not None:
                raise RuntimeError("stage=player7_ready 7 服玩家服务未确认启动")
            try:
                addr7, boot7 = parse_ready_line(raw_ready7)
            except RuntimeError:
                raise RuntimeError("stage=player7_ready 7 服玩家启动输出无效") from None
            if addr1 == addr7:
                raise RuntimeError("stage=player7_ready 1 服与 7 服监听地址冲突")
            _emit_multi_sid_stage(verbose, stage, "ok")

            stage = "account_issue"
            try:
                account_res = subprocess.run(
                    [account_bin, "--multi-sid"],
                    input=(aes_key + "\n").encode("ascii"),
                    capture_output=True,
                    env=env_account,
                    timeout=account_timeout,
                )
            except subprocess.TimeoutExpired:
                raise TimeoutError("stage=account_issue 等待账号服务签发多服票据超时") from None

            account_stderr = (account_res.stderr or b"").decode("utf-8", errors="replace")
            if _contains_secret(account_stderr, secret_values):
                raise RuntimeError("stage=account_issue 账号服务错误输出包含敏感凭据")
            if account_res.returncode != 0 or "panic:" in account_stderr:
                raise RuntimeError("stage=account_issue 账号服务未完成多服票据签发")

            stage = "account_parse"
            raw_account_stdout = account_res.stdout or b""
            json_lines, tokens = parse_multi_sid_account_json(raw_account_stdout)
            secret_values.extend((*json_lines, *tokens))
            if _contains_secret(account_stderr, secret_values):
                raise RuntimeError("stage=account_parse 账号服务错误输出包含敏感凭据")
            _emit_multi_sid_stage(verbose, "account_issue", "ok")

            stage = "janus_multi_sid"
            janus_stdin = (aes_key + "\n").encode("ascii") + raw_account_stdout
            try:
                janus_res = subprocess.run(
                    [
                        janus_bin,
                        "--multi-sid",
                        "--addr", addr1,
                        "--boot", boot1,
                        "--peer-addr", addr7,
                        "--peer-boot", boot7,
                    ],
                    input=janus_stdin,
                    capture_output=True,
                    env=env_janus,
                    timeout=janus_timeout,
                )
            except subprocess.TimeoutExpired:
                raise TimeoutError("stage=janus_multi_sid 等待网关多服跨服只读演示超时") from None

            janus_stderr = (janus_res.stderr or b"").decode("utf-8", errors="replace")
            raw_janus_stdout = janus_res.stdout or b""
            if (
                _contains_secret(raw_janus_stdout, secret_values)
                or _contains_secret(janus_stderr, secret_values)
                or b"login_token" in raw_janus_stdout
                or b"reissued_token" in raw_janus_stdout
            ):
                raise RuntimeError("stage=janus_multi_sid 网关输出包含敏感凭据")

            janus_lines = _split_strict_lf_lines(raw_janus_stdout)
            janus_ok = (
                janus_res.returncode == 0
                and "panic:" not in janus_stderr
                and janus_lines is not None
                and bool(janus_lines)
                and janus_lines[-1] == _MULTI_SID_OK_MARKER
                and sum(1 for line in janus_lines if "MULTI_SID_OK" in line) == 1
            )
            if not janus_ok:
                raise RuntimeError(
                    f"stage=janus_multi_sid 网关多服演示未确认完成（期望末行 {_MULTI_SID_OK_MARKER}）"
                )
            _emit_multi_sid_stage(verbose, stage, "ok")

            stage = "player1_stop"
            p1_lines = _finish_sid_player(
                player1,
                f"MULTI_SID_SAVED {_MULTI_SID_PRIMARY}",
                ("MULTI_SID_OK", "SID_REJECTED", "SID_OK"),
                secret_values,
                shutdown_timeout,
                "1 服玩家服务",
                stage,
            )
            _emit_multi_sid_stage(verbose, stage, "ok")

            stage = "player7_stop"
            p7_lines = _finish_sid_player(
                player7,
                f"MULTI_SID_SAVED {_MULTI_SID_PEER}",
                ("MULTI_SID_OK", "SID_REJECTED", "SID_OK"),
                secret_values,
                shutdown_timeout,
                "7 服玩家服务",
                stage,
            )
            _emit_multi_sid_stage(verbose, stage, "ok")

            for line in (*janus_lines[:-1], *p1_lines, *p7_lines):
                if line:
                    print(line, flush=True)
            succeeded = True
        finally:
            for managed in (player1, player7):
                if managed.proc is not None and managed.proc.poll() is None:
                    managed.proc.kill()
                    managed.proc.wait()
            for managed in (player1, player7):
                managed.drain_stderr()
            if not succeeded:
                _emit_multi_sid_stage(verbose, stage, "failed")

    print(_MULTI_SID_DONE_LINE, flush=True)
    print(_MULTI_SID_OK_MARKER, flush=True)


def interrupt(*_):
    raise KeyboardInterrupt


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--room", type=room_id, help="正整数房间号，默认 72")
    parser.add_argument("--verbose", action="store_true", help="显示网关诊断日志")
    parser.add_argument("--idle", action="store_true", help="等待空闲释放后让两名用户重新读取房间")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--inspect", metavar="FILE", action="append", help="登录原账号，只查询配置中的原房间")
    mode.add_argument("--service", metavar="FILE", action="append", help="使用指定配置登录两个已有账号并操作开发服务")
    mode.add_argument("--player-idle", action="store_true", help="等待玩家空闲退场，在释放期间重连")
    mode.add_argument("--player", action="store_true", help="运行玩家登录、心跳、开包、双人房间与服务重连")
    mode.add_argument("--inventory", action="store_true", help="按开发命令增减同号道具和礼包并重载玩家")
    mode.add_argument("--admin", action="store_true", help="查询物品配置并核对未开放的库存写入")
    mode.add_argument("--unlock", action="store_true", help="解锁和升级角色，重载玩家核对结果")
    mode.add_argument("--broadcast", action="store_true", help="观察单推换址、多播部分失败和全服广播丢回复")
    mode.add_argument("--guild", action="store_true", help="运行公会跨服申请、离线审批、同号隔离与空闲回收重载")
    mode.add_argument("--guild-health", action="store_true", help="运行公会专库独立健康、降级隔离与恢复演示")
    mode.add_argument("--mercury", action="store_true", help="校验权威报文样例并运行正式 Mercury 公告与公会演示")
    mode.add_argument("--sid", action="store_true", help="运行服务端权威选服（PANTHEON_SID=7/1）与票据重连隔离演示")
    mode.add_argument("--multi-sid", action="store_true", help="运行多服同号双在线（PANTHEON_SID=1/7）与受控跨服只读演示")
    args = parser.parse_args()
    if args.service is not None or args.inspect is not None:
        paths = args.inspect or args.service
        if (len(paths) != 1 or not paths[0].strip() or paths[0].startswith("-")
                or args.room is not None or args.idle or args.verbose):
            parser.error("--service 和 --inspect 各需独立使用并指定配置文件")
        flags = ["--inspect"] if args.inspect else []
        try:
            os.execv(HERE / "roma-service", ["roma-service", *flags, paths[0]])
        except OSError:
            sys.exit("无法启动服务客户端，请检查 roma-service 是否存在且可执行")
    if (args.player or args.player_idle or args.unlock or args.admin or args.inventory or args.broadcast or args.guild or args.guild_health or args.mercury or args.sid or args.multi_sid) and (args.room is not None or args.idle):
        parser.error("--room 和 --idle 仅限房间模式")
    signal.signal(signal.SIGTERM, interrupt)
    try:
        if args.multi_sid:
            run_multi_sid(args.verbose)
        elif args.sid:
            run_sid(args.verbose)
        elif args.mercury:
            run_mercury(args.verbose)
        elif args.guild_health:
            run_guild_health(args.verbose)
        elif args.guild:
            run_guild(args.verbose)
        elif args.broadcast:
            run_client([HERE / "roma-broadcast"], "BROADCAST OK", args.verbose, 30)
            print("完成 · 公开多播 · 部分失败未重发")
        elif args.inventory:
            run_client([HERE / "roma-player", "--inventory"], "INVENTORY OK", args.verbose, 15)
            print("完成 · 道具与礼包独立计数 · 重载余额一致")
        elif args.admin:
            run_client([HERE / "roma-player", "--admin"], "ADMIN OK", args.verbose, 15)
            print("完成 · 管理查询成功 · 未发放道具")
        elif args.unlock:
            run_client([HERE / "roma-player", "--unlock"], "UNLOCKED 17 2", args.verbose, 30)
            print("完成 · 玩家 17 · 角色 2 已解锁 · 重载核对通过")
        elif args.player_idle:
            print("等待玩家空闲退场与重连（约 16 秒）…", flush=True)
            run_client([HERE / "roma-player", "--player-idle"], "REACTIVATED 17 2", args.verbose, 40)
            print("完成 · 玩家 17 · 第 2 代 · 已重载并释放")
        elif args.player:
            run_player(args.verbose)
        else:
            run(args.room or "72", args.verbose, args.idle)
    except KeyboardInterrupt:
        sys.exit(130)
    except (OSError, RuntimeError, UnicodeError, subprocess.TimeoutExpired) as exc:
        sys.exit(f"演示失败 · {exc}")
