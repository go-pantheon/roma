"""Synchronous resource snapshot of one live, direct child."""

import ctypes
import os
from pathlib import Path
import struct
import sys


def _check_child(ppid, exited):
    if exited:
        raise ProcessLookupError("process exited")
    if ppid != os.getpid():
        raise ChildProcessError("expected a direct child")


if sys.platform == "darwin":
    # sys/proc_info.h: proc_bsdinfo (136 bytes) followed by proc_taskinfo.
    # status, ppid, resident size, user/system Mach ticks, thread count.
    _TASK = struct.Struct("=4xI8xI116x8xQQQ52xi8x")
    _pidinfo = ctypes.CDLL("/usr/lib/libproc.dylib", use_errno=True).proc_pidinfo
    _pidinfo.argtypes = (ctypes.c_int, ctypes.c_int, ctypes.c_uint64,
                         ctypes.c_void_p, ctypes.c_int)
    _timebase = (ctypes.c_uint32 * 2)()
    if ctypes.CDLL(None).mach_timebase_info(_timebase) != 0:
        raise OSError("mach_timebase_info failed")


def _darwin(pid):
    buf = ctypes.create_string_buffer(_TASK.size)
    if _pidinfo(pid, 2, 0, buf, len(buf)) != len(buf):  # PROC_PIDTASKALLINFO
        raise OSError(ctypes.get_errno(), "cannot read task info")
    status, ppid, rss, user, system, threads = _TASK.unpack(buf)
    _check_child(ppid, status == 5)  # SZOMB

    # PROC_PIDLISTFDS returns bytes, with two 32-bit fields per entry.
    size = 64 * 8
    while True:
        buf = ctypes.create_string_buffer(size)
        ctypes.set_errno(0)
        n = _pidinfo(pid, 1, 0, buf, size)
        if n < 0 or (n == 0 and ctypes.get_errno()) or n % 8:
            raise OSError(ctypes.get_errno(), "cannot list file descriptors")
        if n < size:
            break
        size *= 2
    seconds = (user + system) * _timebase[0] / _timebase[1] / 1e9
    return seconds, rss, n // 8, threads


def _linux(pid):
    root = Path("/proc") / str(pid)
    # Field 2 can contain spaces and parentheses. Fields below start at 3.
    fields = (root / "stat").read_bytes().rsplit(b")", 1)[1].split()
    _check_child(int(fields[1]), fields[0] in (b"Z", b"X"))
    seconds = (int(fields[11]) + int(fields[12])) / os.sysconf("SC_CLK_TCK")
    rss = int(fields[21]) * os.sysconf("SC_PAGE_SIZE")
    return seconds, rss, len(os.listdir(root / "fd")), int(fields[17])


def sample(pid: int) -> dict:
    """CPU is cumulative user + system seconds. Threads are OS threads."""
    if type(pid) is not int or not 0 < pid < 2**31:
        raise ValueError("expected a positive PID")
    if sys.platform == "darwin":
        read = _darwin
    elif sys.platform == "linux":
        read = _linux
    else:
        raise NotImplementedError(sys.platform)
    cpu, rss, fds, threads = read(pid)
    # Exit may close all FDs between reads. Leave reaping to the caller.
    if hasattr(os, "waitid") and os.waitid(
        os.P_PID, pid, os.WEXITED | os.WNOHANG | os.WNOWAIT
    ):
        raise ProcessLookupError("process exited during sampling")
    return dict(pid=pid, cpu_seconds=cpu, rss_bytes=rss, fd_count=fds,
                threads=threads, unsupported=["gc", "goroutines", "network"])
