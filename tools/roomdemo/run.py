"""Run the two packaged processes on a local, trusted machine."""
import argparse
import os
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


def endpoint(room):
    deadline = time.monotonic() + 10
    line = b""
    while len(line) < 256 and not line.endswith(b"\n"):
        remaining = deadline - time.monotonic()
        if remaining <= 0 or not select.select([room.stdout], [], [], remaining)[0]:
            raise TimeoutError("房间服务启动超时")
        chunk = os.read(room.stdout.fileno(), 256)
        if not chunk:
            break
        line += chunk
    match = re.fullmatch(r"READY (127\.0\.0\.1:[0-9]{1,5}) (\S+)\n", line.decode("ascii"))
    if not match or room.poll() is not None:
        raise RuntimeError("房间服务没有报告有效的回环地址")
    return match.groups()


def run(number, verbose):
    print(f"本地双人房间 {number} · 临时账号签发 · 进程内存储，退出即清空", flush=True)
    with subprocess.Popen([HERE / "roma-room", "--room", number], encoding="utf-8",
                          stdin=subprocess.PIPE, stdout=subprocess.PIPE) as room:
        try:
            addr, boot = endpoint(room)
            result = subprocess.run(
                [HERE / "janus-room", "--room", number, "--addr", addr, "--boot", boot],
                stdin=subprocess.DEVNULL, capture_output=True, encoding="utf-8", timeout=25,
            )
            lines = result.stdout.splitlines()
            success = result.returncode == 0 and lines and lines[-1] == f"DONE {number}"
            if verbose or not success:
                print(result.stderr, end="", file=sys.stderr)
            print("\n".join(lines[:-1] if success else lines), flush=True)
            if not success:
                raise RuntimeError("网关或客户端未完成双人流程")
            # EOF requests shutdown. Only Roma judges whether its checkpoint succeeded.
            report, _ = room.communicate(timeout=10)
            saved = re.fullmatch(rf"SAVED {number} ([1-9][0-9]*)\n", report)
            if room.returncode or not saved:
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
    args = parser.parse_args()
    signal.signal(signal.SIGTERM, interrupt)
    try:
        run(args.room, args.verbose)
    except KeyboardInterrupt:
        sys.exit(130)
    except (OSError, RuntimeError, UnicodeError, subprocess.TimeoutExpired) as exc:
        sys.exit(f"演示失败 · {exc}")
