"""默认仅在本机运行。--inspect 登录开发环境查房，--service 会写入房间数据。"""
import argparse
from contextlib import contextmanager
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


def run_client(cmd, marker, verbose, timeout):
    result = subprocess.run(cmd, stdin=subprocess.DEVNULL, capture_output=True,
                            encoding="utf-8", timeout=timeout)
    lines = result.stdout.splitlines()
    success = result.returncode == 0 and lines and lines[-1] == marker
    if verbose or not success:
        print(result.stderr, end="", file=sys.stderr)
    print("\n".join(lines[:-1] if success else lines), flush=True)
    if not success:
        raise RuntimeError("演示程序未完成流程")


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
                   "PLAYER OK", verbose, 32)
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
                    "--activation", activation], "REJOINED 17 1", verbose, 12)
        report, _ = player.communicate(timeout=15)
        if player.returncode or report != b"RELEASED 17 1\n":
            raise RuntimeError("玩家服务未确认同一代重连和最终释放")
        print("完成 · 玩家 17 · 第 1 代 · 已保存并释放")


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
    if (args.player or args.player_idle or args.unlock or args.admin or args.inventory or args.broadcast) and (args.room is not None or args.idle):
        parser.error("--room 和 --idle 仅限房间模式")
    signal.signal(signal.SIGTERM, interrupt)
    try:
        if args.broadcast:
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
