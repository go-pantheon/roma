"""Run the two packaged processes on a local, trusted machine."""
import argparse
from pathlib import Path
import re
import select
import signal
import subprocess
import sys
import time

HERE = Path(__file__).resolve().parent


def room_id(value):
    if not re.fullmatch(r"[0-9]{1,19}", value) or not 0 < int(value) < 2**63:
        raise argparse.ArgumentTypeError("房间号必须为 1 到 9223372036854775807 之间的整数")
    return str(int(value))


def event(room, pattern, timeout, stage):
    deadline = time.monotonic() + timeout
    line = b""
    while len(line) < 256 and not line.endswith(b"\n"):
        remaining = deadline - time.monotonic()
        if remaining <= 0 or not select.select([room.stdout], [], [], remaining)[0]:
            raise TimeoutError(f"等待房间服务{stage}超时")
        chunk = room.stdout.read(256)
        if not chunk:
            break
        line += chunk
    match = re.fullmatch(pattern + r"\n", line.decode("ascii"))
    if not match or room.poll() is not None:
        raise RuntimeError(f"房间服务未确认{stage}")
    return match.groups()


def gateway(number, addr, boot, verbose, resume=False):
    cmd = [HERE / "janus-room", "--room", number, "--addr", addr, "--boot", boot]
    if resume:
        cmd.append("--resume")
    result = subprocess.run(cmd, stdin=subprocess.DEVNULL, capture_output=True,
                            encoding="utf-8", timeout=25)
    lines = result.stdout.splitlines()
    marker = "RESUMED" if resume else "DONE"
    success = result.returncode == 0 and lines and lines[-1] == f"{marker} {number}"
    if verbose or not success:
        print(result.stderr, end="", file=sys.stderr)
    print("\n".join(lines[:-1] if success else lines), flush=True)
    if not success:
        raise RuntimeError("网关或客户端未完成双人流程")


def run(number, verbose, idle):
    print(f"本地双人房间 {number} · 临时账号签发 · 进程内存储，退出即清空", flush=True)
    cmd = [HERE / "roma-room", "--room", number]
    if idle:
        cmd.append("--idle")
    with subprocess.Popen(cmd, bufsize=0, stdin=subprocess.PIPE, stdout=subprocess.PIPE) as room:
        try:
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
        finally:
            if room.poll() is None:
                room.kill()
                room.wait()


def interrupt(*_):
    raise KeyboardInterrupt


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--room", type=room_id, default="72", help="正整数房间号，默认 72")
    parser.add_argument("--verbose", action="store_true", help="显示网关诊断日志")
    parser.add_argument("--idle", action="store_true", help="等待空闲释放后让两名用户重新读取房间")
    args = parser.parse_args()
    signal.signal(signal.SIGTERM, interrupt)
    try:
        run(args.room, args.verbose, args.idle)
    except KeyboardInterrupt:
        sys.exit(130)
    except (OSError, RuntimeError, UnicodeError, subprocess.TimeoutExpired) as exc:
        sys.exit(f"演示失败 · {exc}")
