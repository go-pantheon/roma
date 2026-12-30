"""Unit tests for run.py --guild orchestration and strict validation."""
from contextlib import redirect_stderr, redirect_stdout
import io
import os
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import tempfile
import unittest

ROOMDEMO_DIR = Path(__file__).resolve().parent
sys.path.insert(0, str(ROOMDEMO_DIR))
import check
import run


def _write_executable(path, script):
    path.write_text(script, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


class ParseReadyLineTests(unittest.TestCase):
    def test_accepts_valid_loopback_ready(self):
        self.assertEqual(
            run.parse_ready_line(b"READY 127.0.0.1:41234 boot-72\n"),
            ("127.0.0.1:41234", "boot-72"),
        )
        self.assertEqual(
            run.parse_ready_line(b"READY 127.0.0.1:1 b\n"),
            ("127.0.0.1:1", "b"),
        )
        self.assertEqual(
            run.parse_ready_line(b"READY 127.0.0.1:65535 BOOT_A9\n"),
            ("127.0.0.1:65535", "BOOT_A9"),
        )

    def test_rejects_non_loopback_and_malformed_ready(self):
        bad_lines = (
            b"",
            b"READY 127.0.0.1:41234 boot-72",
            b"READY 127.0.0.1:41234 boot-72\r\n",
            b"READY localhost:41234 boot-72\n",
            b"READY 192.0.2.1:41234 boot-72\n",
            b"READY 0.0.0.0:41234 boot-72\n",
            b"READY [::1]:41234 boot-72\n",
            b"READY 127.0.0.1:0 boot-72\n",
            b"READY 127.0.0.1:08080 boot-72\n",
            b"READY 127.0.0.1:65536 boot-72\n",
            b"READY 127.0.0.1:41234\n",
            b"READY 127.0.0.1:41234 boot extra\n",
            b"OTHER 127.0.0.1:41234 boot-72\n",
            b"READY 127.0.0.1:41234 \xc3\xa9\n",
        )
        for raw in bad_lines:
            with self.subTest(raw=raw), self.assertRaises(RuntimeError):
                run.parse_ready_line(raw)


class RunGuildOrchestrationTests(unittest.TestCase):
    def _make_package(self, tmp, roma_body, janus_body):
        pkg = Path(tmp)
        shutil.copy(ROOMDEMO_DIR / "run.py", pkg / "run.py")
        _write_executable(pkg / "roma-room", f"#!{sys.executable}\n{roma_body}")
        _write_executable(pkg / "janus-room", f"#!{sys.executable}\n{janus_body}")
        return pkg

    def _run_cli(self, pkg, *extra_args, timeout=15):
        return subprocess.run(
            [sys.executable, "-I", str(pkg / "run.py"), *extra_args],
            stdin=subprocess.DEVNULL,
            capture_output=True,
            encoding="utf-8",
            timeout=timeout,
        )

    def test_happy_path_enforces_strict_idle_ordering_and_stdin_eof(self):
        with tempfile.TemporaryDirectory() as tmp:
            trace_file = Path(tmp) / "trace.log"
            state_dir = Path(tmp) / "state"
            state_dir.mkdir()
            roma_body = f"""
import pathlib, sys, time
assert sys.argv[1:] == ["--guild"], sys.argv
trace = pathlib.Path({str(trace_file)!r})
state = pathlib.Path({str(state_dir)!r})
def log(msg):
    with trace.open("a", encoding="utf-8") as f:
        f.write(msg + "\\n")
log("roma:ready")
sys.stdout.write("READY 127.0.0.1:43210 boot-guild-72\\n")
sys.stdout.flush()
for phase, ver in (("setup", 3), ("approve", 4), ("restore", 4)):
    marker = state / f"{{phase}}.done"
    deadline = time.monotonic() + 5
    while not marker.exists():
        if time.monotonic() > deadline:
            sys.exit("timeout waiting phase " + phase)
        time.sleep(0.01)
    log(f"roma:idle:{{phase}}:{{ver}}")
    sys.stdout.write(f"GUILD_IDLE {{ver}}\\n")
    sys.stdout.flush()
sys.stdin.read()
log("roma:eof")
sys.stdout.write("GUILD_SAVED 4\\n")
sys.stdout.flush()
"""
            janus_body = f"""
import pathlib, sys
args = sys.argv[1:]
assert len(args) == 6 and args[0] == "--guild" and args[2] == "--addr" and args[4] == "--boot", args
phase, addr, boot = args[1], args[3], args[5]
assert addr == "127.0.0.1:43210" and boot == "boot-guild-72", (addr, boot)
trace = pathlib.Path({str(trace_file)!r})
state = pathlib.Path({str(state_dir)!r})
with trace.open("a", encoding="utf-8") as f:
    f.write(f"janus:{{phase}}\\n")
(state / f"{{phase}}.done").write_text("ok", encoding="utf-8")
sys.stdout.write(f"phase {{phase}} verified\\nGUILD_OK\\n")
sys.stdout.flush()
"""
            pkg = self._make_package(tmp, roma_body, janus_body)
            res = self._run_cli(pkg, "--guild")
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual(res.stderr, "")
            check.verify_guild_demo_output(res.stdout, res.stderr, res.returncode)
            self.assertIn("phase setup verified", res.stdout)
            self.assertIn("phase approve verified", res.stdout)
            self.assertIn("phase restore verified", res.stdout)
            events = trace_file.read_text(encoding="utf-8").splitlines()
            self.assertEqual(
                events,
                [
                    "roma:ready",
                    "janus:setup",
                    "roma:idle:setup:3",
                    "janus:approve",
                    "roma:idle:approve:4",
                    "janus:restore",
                    "roma:idle:restore:4",
                    "roma:eof",
                ],
            )

    def test_rejects_non_loopback_ready_without_invoking_janus(self):
        with tempfile.TemporaryDirectory() as tmp:
            called = Path(tmp) / "janus.called"
            roma_body = """
import sys
sys.stdout.write("READY 192.0.2.9:9100 boot-1\\n")
sys.stdout.flush()
sys.stdin.read()
"""
            janus_body = f"""
import pathlib
pathlib.Path({str(called)!r}).write_text("yes", encoding="utf-8")
"""
            pkg = self._make_package(tmp, roma_body, janus_body)
            res = self._run_cli(pkg, "--guild")
            self.assertNotEqual(res.returncode, 0)
            self.assertNotIn("GUILD_OK", res.stdout)
            self.assertFalse(called.exists())

    def test_rejects_wrong_idle_version_and_aborts_before_next_phase(self):
        with tempfile.TemporaryDirectory() as tmp:
            phases = Path(tmp) / "phases.log"
            roma_body = """
import sys
sys.stdout.write("READY 127.0.0.1:43211 boot-1\\n")
sys.stdout.flush()
sys.stdout.write("GUILD_IDLE 2\\n")
sys.stdout.flush()
sys.stdin.read()
"""
            janus_body = f"""
import pathlib, sys
with pathlib.Path({str(phases)!r}).open("a", encoding="utf-8") as f:
    f.write(sys.argv[2] + "\\n")
sys.stdout.write("GUILD_OK\\n")
"""
            pkg = self._make_package(tmp, roma_body, janus_body)
            res = self._run_cli(pkg, "--guild")
            self.assertNotEqual(res.returncode, 0)
            self.assertNotIn("GUILD_OK", res.stdout)
            self.assertEqual(phases.read_text(encoding="utf-8").splitlines(), ["setup"])

    def test_rejects_janus_failure_or_missing_marker_without_leaking_guild_ok(self):
        cases = (
            ("nonzero_with_marker", "import sys\nsys.stdout.write('GUILD_OK\\n')\nsys.exit(1)\n"),
            ("missing_marker", "import sys\nsys.stdout.write('done\\n')\n"),
            ("duplicate_marker", "import sys\nsys.stdout.write('GUILD_OK\\nGUILD_OK\\n')\n"),
            ("panic_stderr", "import sys\nsys.stderr.write('panic: boom\\n')\nsys.stdout.write('GUILD_OK\\n')\n"),
        )
        for name, janus_body in cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                roma_body = """
import sys
sys.stdout.write("READY 127.0.0.1:43212 boot-1\\n")
sys.stdout.flush()
sys.stdin.read()
"""
                pkg = self._make_package(tmp, roma_body, janus_body)
                res = self._run_cli(pkg, "--guild")
                self.assertNotEqual(res.returncode, 0)
                self.assertNotIn("GUILD_OK", res.stdout)

    def test_rejects_wrong_saved_version_or_roma_nonzero_exit(self):
        for name, final_line, code in (
            ("wrong_saved_ver", "GUILD_SAVED 3\\n", 0),
            ("extra_trailing_line", "GUILD_SAVED 4\\nEXTRA\\n", 0),
            ("nonzero_exit", "GUILD_SAVED 4\\n", 1),
        ):
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                roma_body = f"""
import sys
sys.stdout.write("READY 127.0.0.1:43213 boot-1\\n")
sys.stdout.flush()
for ver in (3, 4, 4):
    sys.stdout.write(f"GUILD_IDLE {{ver}}\\n")
    sys.stdout.flush()
sys.stdin.read()
sys.stdout.write("{final_line}")
sys.stdout.flush()
sys.exit({code})
"""
                janus_body = "import sys\nsys.stdout.write('GUILD_OK\\n')\n"
                pkg = self._make_package(tmp, roma_body, janus_body)
                res = self._run_cli(pkg, "--guild")
                self.assertNotEqual(res.returncode, 0)
                self.assertNotIn("GUILD_OK", res.stdout)

    def test_timeout_cleans_up_roma_child_process(self):
        with tempfile.TemporaryDirectory() as tmp:
            pid_file = Path(tmp) / "roma.pid"
            roma_body = f"""
import os, pathlib, time
pathlib.Path({str(pid_file)!r}).write_text(str(os.getpid()), encoding="utf-8")
time.sleep(30)
"""
            janus_body = "import sys\nsys.stdout.write('GUILD_OK\\n')\n"
            pkg = self._make_package(tmp, roma_body, janus_body)
            buf = io.StringIO()
            with redirect_stdout(buf), self.assertRaises(TimeoutError):
                run.run_guild(False, root=pkg, ready_timeout=0.3)
            self.assertNotIn("GUILD_OK", buf.getvalue())
            if pid_file.exists():
                pid = int(pid_file.read_text(encoding="utf-8"))
                with self.assertRaises(ProcessLookupError):
                    os.kill(pid, 0)

    def test_missing_binaries_and_mode_conflicts(self):
        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            shutil.copy(ROOMDEMO_DIR / "run.py", pkg / "run.py")
            res = self._run_cli(pkg, "--guild")
            self.assertNotEqual(res.returncode, 0)
            self.assertNotIn("GUILD_OK", res.stdout)

            for conflict in (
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
                ("--service", "service.json"),
                ("--inspect", "service.json"),
                ("extra",),
            ):
                with self.subTest(conflict=conflict):
                    bad = self._run_cli(pkg, "--guild", *conflict)
                    self.assertEqual(bad.returncode, 2)
                    self.assertEqual(bad.stdout, "")


class RunGuildHealthOrchestrationTests(unittest.TestCase):
    def _make_package(self, tmp, roma_body, janus_body):
        pkg = Path(tmp)
        shutil.copy(ROOMDEMO_DIR / "run.py", pkg / "run.py")
        _write_executable(pkg / "roma-room", f"#!{sys.executable}\n{roma_body}")
        _write_executable(pkg / "janus-room", f"#!{sys.executable}\n{janus_body}")
        return pkg

    def _run_cli(self, pkg, *extra_args, timeout=15):
        return subprocess.run(
            [sys.executable, "-I", str(pkg / "run.py"), *extra_args],
            stdin=subprocess.DEVNULL,
            capture_output=True,
            encoding="utf-8",
            timeout=timeout,
        )

    def test_happy_path_relays_controls_verbatim_and_verifies_ordering(self):
        with tempfile.TemporaryDirectory() as tmp:
            trace_file = Path(tmp) / "trace.log"
            roma_body = f"""
import pathlib, sys
assert sys.argv[1:] == ["--guild-health"], sys.argv
trace = pathlib.Path({str(trace_file)!r})
def log(msg):
    with trace.open("a", encoding="utf-8") as f:
        f.write(msg + "\\n")
log("roma:ready")
sys.stdout.write("READY 127.0.0.1:43220 boot-gh-72\\n")
sys.stdout.flush()
line1 = sys.stdin.readline()
assert line1 == "PROBE_DOWN\\n", repr(line1)
log("roma:got_down")
sys.stdout.write("DEGRADED\\n")
sys.stdout.flush()
line2 = sys.stdin.readline()
assert line2 == "PROBE_UP\\n", repr(line2)
log("roma:got_up")
sys.stdout.write("RECOVERED\\n")
sys.stdout.flush()
rest = sys.stdin.read()
assert rest == "", repr(rest)
log("roma:eof")
sys.stdout.write("GUILD_ROOM_OK\\n")
sys.stdout.flush()
"""
            janus_body = f"""
import pathlib, sys
args = sys.argv[1:]
assert args == ["--guild-health", "--addr", "127.0.0.1:43220", "--boot", "boot-gh-72"], args
trace = pathlib.Path({str(trace_file)!r})
def log(msg):
    with trace.open("a", encoding="utf-8") as f:
        f.write(msg + "\\n")
log("janus:setup")
sys.stdout.write("setup ok\\nPROBE_DOWN\\n")
sys.stdout.flush()
ack1 = sys.stdin.readline()
assert ack1 == "DEGRADED\\n", repr(ack1)
log("janus:degraded_checked")
sys.stdout.write("degraded ok\\nPROBE_UP\\n")
sys.stdout.flush()
ack2 = sys.stdin.readline()
assert ack2 == "RECOVERED\\n", repr(ack2)
log("janus:recovered_checked")
sys.stdout.write("recovered ok\\nGUILD_GATE_OK\\n")
sys.stdout.flush()
"""
            pkg = self._make_package(tmp, roma_body, janus_body)
            res = self._run_cli(pkg, "--guild-health")
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual(res.stderr, "")
            lines = res.stdout.splitlines()
            self.assertEqual(lines[-1], "GUILD_HEALTH_OK")
            self.assertEqual(lines.count("GUILD_HEALTH_OK"), 1)
            self.assertIn("setup ok", lines)
            self.assertIn("degraded ok", lines)
            self.assertIn("recovered ok", lines)
            self.assertEqual(
                trace_file.read_text(encoding="utf-8").splitlines(),
                [
                    "roma:ready",
                    "janus:setup",
                    "roma:got_down",
                    "janus:degraded_checked",
                    "roma:got_up",
                    "janus:recovered_checked",
                    "roma:eof",
                ],
            )

    def test_rejects_bad_order_missing_markers_and_panics(self):
        roma_ok = """
import sys
sys.stdout.write("READY 127.0.0.1:43221 boot-1\\n")
sys.stdout.flush()
if sys.stdin.readline() == "PROBE_DOWN\\n":
    sys.stdout.write("DEGRADED\\n")
    sys.stdout.flush()
if sys.stdin.readline() == "PROBE_UP\\n":
    sys.stdout.write("RECOVERED\\n")
    sys.stdout.flush()
sys.stdin.read()
sys.stdout.write("GUILD_ROOM_OK\\n")
sys.stdout.flush()
"""
        janus_ok = """
import sys
sys.stdout.write("PROBE_DOWN\\n")
sys.stdout.flush()
assert sys.stdin.readline() == "DEGRADED\\n"
sys.stdout.write("PROBE_UP\\n")
sys.stdout.flush()
assert sys.stdin.readline() == "RECOVERED\\n"
sys.stdout.write("GUILD_GATE_OK\\n")
sys.stdout.flush()
"""
        cases = (
            ("non_loopback_ready", "import sys\nsys.stdout.write('READY 192.0.2.1:9100 b\\n')\nsys.stdout.flush()\nsys.stdin.read()\n", janus_ok),
            ("janus_probe_up_first", roma_ok, "import sys\nsys.stdout.write('PROBE_UP\\n')\n"),
            ("roma_wrong_degraded", "import sys\nsys.stdout.write('READY 127.0.0.1:43221 b\\n')\nsys.stdout.flush()\nsys.stdin.readline()\nsys.stdout.write('RECOVERED\\n')\nsys.stdout.flush()\nsys.stdin.read()\n", janus_ok),
            ("janus_missing_gate_ok", roma_ok, "import sys\nsys.stdout.write('PROBE_DOWN\\n')\nsys.stdout.flush()\nsys.stdin.readline()\nsys.stdout.write('PROBE_UP\\n')\nsys.stdout.flush()\nsys.stdin.readline()\nsys.stdout.write('done\\n')\n"),
            ("janus_panic_stderr", roma_ok, "import sys\nsys.stderr.write('panic: boom\\n')\n" + janus_ok),
            ("roma_missing_room_ok", roma_ok.replace("GUILD_ROOM_OK", "OTHER"), janus_ok),
            ("roma_nonzero_exit", roma_ok + "sys.exit(1)\n", janus_ok),
        )
        for name, rb, jb in cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                pkg = self._make_package(tmp, rb, jb)
                res = self._run_cli(pkg, "--guild-health")
                self.assertNotEqual(res.returncode, 0, name)
                self.assertNotIn("GUILD_HEALTH_OK", res.stdout, name)

    def test_timeout_cleans_up_children_and_rejects_mode_conflicts(self):
        with tempfile.TemporaryDirectory() as tmp:
            pid_file = Path(tmp) / "roma.pid"
            roma_body = f"""
import os, pathlib, time
pathlib.Path({str(pid_file)!r}).write_text(str(os.getpid()), encoding="utf-8")
time.sleep(30)
"""
            pkg = self._make_package(tmp, roma_body, "import sys\nsys.exit(0)\n")
            buf = io.StringIO()
            with redirect_stdout(buf), self.assertRaises(TimeoutError):
                run.run_guild_health(False, root=pkg, ready_timeout=0.3)
            self.assertNotIn("GUILD_HEALTH_OK", buf.getvalue())
            if pid_file.exists():
                pid = int(pid_file.read_text(encoding="utf-8"))
                with self.assertRaises(ProcessLookupError):
                    os.kill(pid, 0)

            for conflict in (
                ("--guild",),
                ("--mercury",),
                ("--sid",),
                ("--room", "72"),
                ("--idle",),
                ("--player",),
                ("--broadcast",),
                ("--multi-sid",),
                ("--service", "service.json"),
                ("--inspect", "service.json"),
                ("extra",),
            ):
                with self.subTest(conflict=conflict):
                    bad = self._run_cli(pkg, "--guild-health", *conflict)
                    self.assertEqual(bad.returncode, 2)
                    self.assertEqual(bad.stdout, "")


class RunMercuryOrchestrationTests(unittest.TestCase):
    def _make_package(self, tmp, roma_body, janus_body, frames_json='{"version":1,"frames":[]}\n'):
        pkg = Path(tmp)
        shutil.copy(ROOMDEMO_DIR / "run.py", pkg / "run.py")
        _write_executable(pkg / "roma-room", f"#!{sys.executable}\n{roma_body}")
        _write_executable(pkg / "janus-room", f"#!{sys.executable}\n{janus_body}")
        if frames_json is not None:
            docs = pkg / "contract" / "docs"
            docs.mkdir(parents=True, exist_ok=True)
            (docs / "client-frames.json").write_text(frames_json, encoding="utf-8")
        return pkg

    def _run_cli(self, pkg, *extra_args, timeout=15):
        return subprocess.run(
            [sys.executable, "-I", str(pkg / "run.py"), *extra_args],
            stdin=subprocess.DEVNULL,
            capture_output=True,
            encoding="utf-8",
            timeout=timeout,
        )

    def test_happy_path_forwards_contract_and_two_notice_lines_only(self):
        with tempfile.TemporaryDirectory() as tmp:
            frames_payload = '{"version":1,"frames":[{"name":"n1"}]}\n'
            got_janus_in = Path(tmp) / "janus.in"
            got_roma_in = Path(tmp) / "roma.in"
            janus_body = f"""
import pathlib, sys
assert sys.argv[1:] == ["--client-frames"], sys.argv
pathlib.Path({str(got_janus_in)!r}).write_bytes(sys.stdin.buffer.read())
sys.stdout.write("080710012a026131\\n080710012a026132\\nCLIENT_FRAMES_OK\\n")
sys.stdout.flush()
"""
            roma_body = f"""
import pathlib, sys
assert sys.argv[1:] == ["--mercury"], sys.argv
pathlib.Path({str(got_roma_in)!r}).write_bytes(sys.stdin.buffer.read())
sys.stdout.write("MERCURY_OK\\n")
sys.stdout.flush()
"""
            pkg = self._make_package(tmp, roma_body, janus_body, frames_json=frames_payload)
            res = self._run_cli(pkg, "--mercury")
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual(res.stderr, "")
            self.assertEqual(res.stdout, "MERCURY_OK\n")
            self.assertEqual(got_janus_in.read_text(encoding="utf-8"), frames_payload)
            self.assertEqual(
                got_roma_in.read_text(encoding="utf-8"),
                "080710012a026131\n080710012a026132\n",
            )

    def test_rejects_bad_janus_or_roma_outputs_and_missing_contract(self):
        roma_ok = "import sys\nsys.stdout.write('MERCURY_OK\\n')\n"
        janus_ok = "import sys\nsys.stdout.write('080710012a026131\\n080710012a026132\\nCLIENT_FRAMES_OK\\n')\n"
        cases = (
            ("janus_nonzero", roma_ok, janus_ok + "sys.exit(1)\n"),
            ("janus_panic", roma_ok, "import sys\nsys.stderr.write('panic: x\\n')\n" + janus_ok),
            ("janus_one_notice", roma_ok, "import sys\nsys.stdout.write('080710012a026131\\nCLIENT_FRAMES_OK\\n')\n"),
            ("janus_three_notices", roma_ok, "import sys\nsys.stdout.write('aa\\nbb\\ncc\\nCLIENT_FRAMES_OK\\n')\n"),
            ("janus_missing_marker", roma_ok, "import sys\nsys.stdout.write('aa\\nbb\\nOTHER\\n')\n"),
            ("janus_uppercase_hex", roma_ok, "import sys\nsys.stdout.write('AA\\nbb\\nCLIENT_FRAMES_OK\\n')\n"),
            ("janus_odd_hex", roma_ok, "import sys\nsys.stdout.write('aaa\\nbb\\nCLIENT_FRAMES_OK\\n')\n"),
            ("janus_duplicate_notice", roma_ok, "import sys\nsys.stdout.write('aa\\naa\\nCLIENT_FRAMES_OK\\n')\n"),
            ("janus_crlf", roma_ok, "import sys\nsys.stdout.write('aa\\r\\nbb\\r\\nCLIENT_FRAMES_OK\\r\\n')\n"),
            ("roma_nonzero", roma_ok + "sys.exit(1)\n", janus_ok),
            ("roma_panic", "import sys\nsys.stderr.write('panic: y\\n')\n" + roma_ok, janus_ok),
            ("roma_missing_marker", "import sys\nsys.stdout.write('DONE\\n')\n", janus_ok),
            ("roma_duplicate_marker", "import sys\nsys.stdout.write('MERCURY_OK\\nMERCURY_OK\\n')\n", janus_ok),
        )
        for name, rb, jb in cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                pkg = self._make_package(tmp, rb, jb)
                res = self._run_cli(pkg, "--mercury")
                self.assertNotEqual(res.returncode, 0, name)
                self.assertNotIn("MERCURY_OK", res.stdout, name)

        with tempfile.TemporaryDirectory() as tmp:
            pkg = self._make_package(tmp, roma_ok, janus_ok, frames_json=None)
            res = self._run_cli(pkg, "--mercury")
            self.assertNotEqual(res.returncode, 0)
            self.assertNotIn("MERCURY_OK", res.stdout)

    def test_rejects_mode_conflicts(self):
        with tempfile.TemporaryDirectory() as tmp:
            pkg = self._make_package(tmp, "", "")
            for conflict in (
                ("--guild",),
                ("--guild-health",),
                ("--sid",),
                ("--room", "72"),
                ("--idle",),
                ("--player",),
                ("--player-idle",),
                ("--unlock",),
                ("--admin",),
                ("--inventory",),
                ("--broadcast",),
                ("--multi-sid",),
                ("--service", "service.json"),
                ("--inspect", "service.json"),
                ("extra",),
            ):
                with self.subTest(conflict=conflict):
                    bad = self._run_cli(pkg, "--mercury", *conflict)
                    self.assertEqual(bad.returncode, 2)
                    self.assertEqual(bad.stdout, "")


class RunPlayerOrchestrationTests(unittest.TestCase):
    PHASE1_PREFIX_LINES = (
        "初建英雄 1 · 初始道具 3 余额 10",
        "连续心跳成功（2 次）",
        "超差拒绝后正常心跳成功",
        "礼包 1 容量不足",
        "礼包 1 开包成功 · 英雄 2 已解锁",
        "审批后本人 17，成员 82",
    )
    PHASE1_SUFFIX_LINES = (
        "重连后本人 17，成员 82",
        "重载英雄 1 · 开包重载一致 · 重载昵称 Nova17",
        "重载后核对偏移 +30 分钟",
        "连续心跳成功（2 次）",
        "调时归零",
    )

    def _make_package(self, tmp, phase1_bytes, phase2_bytes=b"REJOINED 17 1\n", phase2_called_file=None):
        pkg = Path(tmp)
        shutil.copy(ROOMDEMO_DIR / "run.py", pkg / "run.py")
        _write_executable(
            pkg / "roma-room",
            f"#!{sys.executable}\n"
            "import sys\n"
            "assert sys.argv[1:] == ['--room', '72'], sys.argv\n"
            "sys.stdout.write('READY 127.0.0.1:43301 boot-room-72\\n')\n"
            "sys.stdout.flush()\n"
            "sys.stdin.read()\n"
            "sys.stdout.write('SAVED 72 3\\n')\n"
            "sys.stdout.flush()\n",
        )
        _write_executable(
            pkg / "roma-player",
            f"#!{sys.executable}\n"
            "import sys\n"
            "if sys.argv[1:] == ['--journey']:\n"
            "    sys.stdout.write('READY 127.0.0.1:43302 boot-player-17\\n')\n"
            "    sys.stdout.flush()\n"
            "    sys.stdin.read()\n"
            "    sys.stdout.write('SAVED 17 2\\n')\n"
            "    sys.stdout.flush()\n"
            "else:\n"
            "    assert sys.argv[1:] == [], sys.argv\n"
            "    sys.stdout.write('READY 127.0.0.1:43303 boot-player-2 act-1\\n')\n"
            "    sys.stdout.flush()\n"
            "    sys.stdin.read()\n"
            "    sys.stdout.write('RELEASED 17 1\\n')\n"
            "    sys.stdout.flush()\n",
        )
        _write_executable(
            pkg / "janus-room",
            f"#!{sys.executable}\n"
            "import sys\n"
            "assert sys.argv[1:] == [\n"
            "    '--player-journey', '--addr', '127.0.0.1:43302', '--boot', 'boot-player-17',\n"
            "    '--room-addr', '127.0.0.1:43301', '--room-boot', 'boot-room-72',\n"
            "], sys.argv\n"
            f"sys.stdout.buffer.write({phase1_bytes!r})\n"
            "sys.stdout.buffer.flush()\n",
        )
        marker_touch = ""
        if phase2_called_file is not None:
            marker_touch = f"import pathlib\npathlib.Path({str(phase2_called_file)!r}).write_text('called', encoding='utf-8')\n"
        _write_executable(
            pkg / "janus-player",
            f"#!{sys.executable}\n"
            "import sys\n"
            + marker_touch
            + "assert sys.argv[1:] == ['--addr', '127.0.0.1:43303', '--boot', 'boot-player-2', '--activation', 'act-1'], sys.argv\n"
            f"sys.stdout.buffer.write({phase2_bytes!r})\n"
            "sys.stdout.buffer.flush()\n",
        )
        return pkg

    def _build_phase1_bytes(self, middle_bytes):
        prefix = ("\n".join(self.PHASE1_PREFIX_LINES) + "\n").encode("utf-8")
        suffix = ("\n".join(self.PHASE1_SUFFIX_LINES) + "\nPLAYER OK\n").encode("utf-8")
        return prefix + middle_bytes + suffix

    def _run_player_cli(self, pkg, timeout=15):
        return check.run_subprocess(
            [sys.executable, "-I", str(pkg / "run.py"), "--player"],
            cwd=str(pkg),
            env={"HOME": str(pkg), "PATH": ""},
            timeout=timeout,
        )

    def test_happy_path_passes_launcher_and_check_verify(self):
        with tempfile.TemporaryDirectory() as tmp:
            phase1 = self._build_phase1_bytes(b"GUILD_DISABLED_ISOLATION_OK\n")
            pkg = self._make_package(tmp, phase1)
            res = self._run_player_cli(pkg)
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual(res.stderr, "")
            check.verify_player_journey_output(res.stdout, res.stderr, res.returncode)

    def test_rejects_spoofed_or_non_lf_isolation_marker_through_launcher(self):
        valid_phase1 = self._build_phase1_bytes(b"GUILD_DISABLED_ISOLATION_OK\n")
        missing_phase1 = self._build_phase1_bytes(b"")
        cases = (
            ("vtab_suffix", self._build_phase1_bytes(b"GUILD_DISABLED_ISOLATION_OK\x0bEXTRA\n"), b"REJOINED 17 1\n", False),
            ("cr_suffix", self._build_phase1_bytes(b"GUILD_DISABLED_ISOLATION_OK\rEXTRA\n"), b"REJOINED 17 1\n", False),
            ("crlf_marker", self._build_phase1_bytes(b"GUILD_DISABLED_ISOLATION_OK\r\n"), b"REJOINED 17 1\n", False),
            ("u2028_suffix", self._build_phase1_bytes("GUILD_DISABLED_ISOLATION_OK\u2028EXTRA\n".encode("utf-8")), b"REJOINED 17 1\n", False),
            ("u2029_suffix", self._build_phase1_bytes("GUILD_DISABLED_ISOLATION_OK\u2029EXTRA\n".encode("utf-8")), b"REJOINED 17 1\n", False),
            ("form_feed_suffix", self._build_phase1_bytes(b"GUILD_DISABLED_ISOLATION_OK\x0cEXTRA\n"), b"REJOINED 17 1\n", False),
            ("nel_suffix", self._build_phase1_bytes("GUILD_DISABLED_ISOLATION_OK\x85EXTRA\n".encode("utf-8")), b"REJOINED 17 1\n", False),
            ("space_suffix", self._build_phase1_bytes(b"GUILD_DISABLED_ISOLATION_OK extra\n"), b"REJOINED 17 1\n", False),
            ("prefix", self._build_phase1_bytes(b"PRE_GUILD_DISABLED_ISOLATION_OK\n"), b"REJOINED 17 1\n", False),
            ("duplicate_in_phase1", self._build_phase1_bytes(b"GUILD_DISABLED_ISOLATION_OK\nGUILD_DISABLED_ISOLATION_OK\n"), b"REJOINED 17 1\n", False),
            ("missing_in_phase1", missing_phase1, b"REJOINED 17 1\n", False),
            ("phase2_spoofs_missing_phase1", missing_phase1, b"GUILD_DISABLED_ISOLATION_OK\nREJOINED 17 1\n", False),
            ("phase2_duplicates_valid_phase1", valid_phase1, b"GUILD_DISABLED_ISOLATION_OK\nREJOINED 17 1\n", True),
        )
        for name, phase1_bytes, phase2_bytes, expect_phase2_called in cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                phase2_called = Path(tmp) / "phase2.called"
                pkg = self._make_package(tmp, phase1_bytes, phase2_bytes, phase2_called_file=phase2_called)
                res = self._run_player_cli(pkg)
                self.assertNotEqual(res.returncode, 0, name)
                self.assertEqual(phase2_called.exists(), expect_phase2_called, name)
                self.assertNotIn("完成 · 玩家", res.stdout, name)
                with self.assertRaises(check.CheckFailure):
                    check.verify_player_journey_output(res.stdout, res.stderr, res.returncode)


class RunSidOrchestrationTests(unittest.TestCase):
    LOGIN_TOKEN = "r73-secret-login-token-value"
    REISSUED_TOKEN = "r73-secret-reissued-token-value"

    def _default_player_body(self, trace_file=None, pid_dir=None, *,
                             sid7_ready="READY 127.0.0.1:43401 boot-sid-7\n",
                             sid1_ready="READY 127.0.0.1:43402 boot-sid-1\n",
                             sid7_final="SID_SAVED 7\n",
                             sid1_final="SID_REJECTED 1\n",
                             sid7_exit=0,
                             sid1_exit=0,
                             sid7_stderr="",
                             sid1_stderr=""):
        trace_stmt = ""
        if trace_file is not None:
            trace_stmt = (
                f"trace = pathlib.Path({str(trace_file)!r})\n"
                "def log(msg):\n"
                "    with trace.open('a', encoding='utf-8') as f:\n"
                "        f.write(msg + '\\n')\n"
            )
        else:
            trace_stmt = "def log(msg):\n    pass\n"
        pid_stmt = ""
        if pid_dir is not None:
            pid_stmt = (
                f"pathlib.Path({str(pid_dir)!r}, f'player-{{sid}}.pid').write_text(str(os.getpid()), encoding='utf-8')\n"
            )
        return (
            "import os, pathlib, sys\n"
            "assert sys.argv[1:] == ['--sid-journey'], sys.argv\n"
            "sid = os.environ.get('PANTHEON_SID')\n"
            "assert sid in ('7', '1'), repr(sid)\n"
            + trace_stmt
            + pid_stmt
            + "if sid == '7':\n"
            + "    log('player7:ready')\n"
            + f"    sys.stdout.write({sid7_ready!r})\n"
            + "    sys.stdout.flush()\n"
            + "    line = sys.stdin.readline()\n"
            + "    assert line == 'STOP\\n', repr(line)\n"
            + "    log('player7:stop')\n"
            + f"    if {sid7_stderr!r}:\n"
            + f"        sys.stderr.write({sid7_stderr!r})\n"
            + f"    sys.stdout.write({sid7_final!r})\n"
            + "    sys.stdout.flush()\n"
            + f"    sys.exit({sid7_exit})\n"
            + "else:\n"
            + "    log('player1:ready')\n"
            + f"    sys.stdout.write({sid1_ready!r})\n"
            + "    sys.stdout.flush()\n"
            + "    line = sys.stdin.readline()\n"
            + "    assert line == 'STOP\\n', repr(line)\n"
            + "    log('player1:stop')\n"
            + f"    if {sid1_stderr!r}:\n"
            + f"        sys.stderr.write({sid1_stderr!r})\n"
            + f"    sys.stdout.write({sid1_final!r})\n"
            + "    sys.stdout.flush()\n"
            + f"    sys.exit({sid1_exit})\n"
        )

    def _default_account_body(self, trace_file=None, key_out_file=None, json_payload=None, stderr="", exit_code=0):
        if json_payload is None:
            json_payload = (
                '{"uid":1114368,"color":"blue","sid":7,'
                f'"login_token":"{self.LOGIN_TOKEN}","reissued_token":"{self.REISSUED_TOKEN}"'
                '}\n'
            )
        trace_stmt = (
            f"with pathlib.Path({str(trace_file)!r}).open('a', encoding='utf-8') as f:\n    f.write('lares:ok\\n')\n"
            if trace_file is not None else ""
        )
        key_stmt = (
            f"pathlib.Path({str(key_out_file)!r}).write_text(key, encoding='utf-8')\n"
            if key_out_file is not None else ""
        )
        return (
            "import os, pathlib, re, sys\n"
            "assert sys.argv[1:] == ['--sid'], sys.argv\n"
            "assert os.environ.get('PANTHEON_SID') == '7', os.environ.get('PANTHEON_SID')\n"
            "raw = sys.stdin.buffer.read()\n"
            "assert raw.endswith(b'\\n') and raw.count(b'\\n') == 1 and b'\\r' not in raw, repr(raw)\n"
            "key = raw[:-1].decode('ascii')\n"
            "assert re.fullmatch(r'[0-9a-f]{32}', key), repr(key)\n"
            "for v in os.environ.values():\n"
            "    assert key not in v\n"
            + key_stmt
            + trace_stmt
            + f"if {stderr!r}:\n"
            + f"    sys.stderr.write({stderr!r})\n"
            + f"sys.stdout.buffer.write({json_payload.encode('utf-8')!r})\n"
            + "sys.stdout.buffer.flush()\n"
            + f"sys.exit({exit_code})\n"
        )

    def _default_janus_body(self, trace_file=None, expected_key_file=None, expected_json_line=None,
                            stdout_bytes=b"SID 7 login/rename/reconnect and SID 1 rejection verified\nSID_OK 7\n",
                            stderr="", exit_code=0):
        trace_stmt = (
            f"with pathlib.Path({str(trace_file)!r}).open('a', encoding='utf-8') as f:\n    f.write('janus:ok\\n')\n"
            if trace_file is not None else ""
        )
        key_check = ""
        if expected_key_file is not None:
            key_check = (
                f"want_key = pathlib.Path({str(expected_key_file)!r}).read_text(encoding='utf-8')\n"
                "assert lines[0] == want_key, (lines[0], want_key)\n"
            )
        json_check = ""
        if expected_json_line is not None:
            json_check = f"assert lines[1] == {expected_json_line!r}, repr(lines[1])\n"
        return (
            "import os, pathlib, re, sys\n"
            "assert sys.argv[1:] == [\n"
            "    '--sid', '--addr', '127.0.0.1:43401', '--boot', 'boot-sid-7',\n"
            "    '--wrong-addr', '127.0.0.1:43402', '--wrong-boot', 'boot-sid-1',\n"
            "], sys.argv\n"
            "assert os.environ.get('PANTHEON_SID') == '7', os.environ.get('PANTHEON_SID')\n"
            "raw = sys.stdin.buffer.read()\n"
            "assert raw.endswith(b'\\n') and b'\\r' not in raw, repr(raw)\n"
            "lines = raw[:-1].decode('utf-8').split('\\n')\n"
            "assert len(lines) == 2, repr(lines)\n"
            "assert re.fullmatch(r'[0-9a-f]{32}', lines[0]), repr(lines[0])\n"
            "for v in os.environ.values():\n"
            "    assert lines[0] not in v\n"
            "    assert lines[1] not in v\n"
            + key_check
            + json_check
            + trace_stmt
            + f"if {stderr!r}:\n"
            + f"    sys.stderr.write({stderr!r})\n"
            + f"sys.stdout.buffer.write({stdout_bytes!r})\n"
            + "sys.stdout.buffer.flush()\n"
            + f"sys.exit({exit_code})\n"
        )

    def _make_package(self, tmp, player_body, account_body, janus_body):
        pkg = Path(tmp)
        shutil.copy(ROOMDEMO_DIR / "run.py", pkg / "run.py")
        _write_executable(pkg / "roma-player", f"#!{sys.executable}\n{player_body}")
        _write_executable(pkg / "lares-account", f"#!{sys.executable}\n{account_body}")
        _write_executable(pkg / "janus-room", f"#!{sys.executable}\n{janus_body}")
        return pkg

    def _run_cli(self, pkg, *extra_args, timeout=15):
        return check.run_subprocess(
            [sys.executable, "-I", str(pkg / "run.py"), *extra_args],
            cwd=str(pkg),
            env={"HOME": str(pkg), "PATH": "", "PANTHEON_SID": "invalid-parent"},
            timeout=timeout,
        )

    def test_happy_path_pipes_key_and_verbatim_json_without_leaks_and_stops_in_order(self):
        with tempfile.TemporaryDirectory() as tmp:
            trace = Path(tmp) / "trace.log"
            key_file = Path(tmp) / "key.txt"
            # Preserve unusual key spacing/order to verify verbatim forwarding without re-serialization.
            verbatim_json_line = (
                '{"sid": 7, "uid": 1114368, "color": "blue", '
                f'"reissued_token": "{self.REISSUED_TOKEN}", "login_token": "{self.LOGIN_TOKEN}"'
                '}'
            )
            pkg_dir = Path(tmp) / "pkg"
            pkg_dir.mkdir()
            pkg = self._make_package(
                pkg_dir,
                self._default_player_body(trace_file=trace),
                self._default_account_body(trace_file=trace, key_out_file=key_file, json_payload=verbatim_json_line + "\n"),
                self._default_janus_body(trace_file=trace, expected_key_file=key_file, expected_json_line=verbatim_json_line),
            )
            before_files = set(os.listdir(pkg))
            res = self._run_cli(pkg, "--sid")
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual(res.stderr, "")
            check.verify_sid_demo_output(res.stdout, res.stderr, res.returncode)
            self.assertIn("SID 7 login/rename/reconnect and SID 1 rejection verified", res.stdout)
            key = key_file.read_text(encoding="utf-8")
            for secret in (key, self.LOGIN_TOKEN, self.REISSUED_TOKEN, verbatim_json_line):
                self.assertNotIn(secret, res.stdout)
                self.assertNotIn(secret, res.stderr)
            self.assertEqual(set(os.listdir(pkg)), before_files)
            events = trace.read_text(encoding="utf-8").splitlines()
            self.assertEqual(set(events[:2]), {"player7:ready", "player1:ready"})
            self.assertEqual(events[2:], ["lares:ok", "janus:ok", "player7:stop", "player1:stop"])

    def test_rejects_bad_lares_account_outputs_without_invoking_janus_or_leaking_secrets(self):
        bad_payloads = (
            ("empty", "", 0),
            ("nonzero", '{"uid":1114368,"color":"blue","sid":7,"login_token":"t1","reissued_token":"t2"}\n', 1),
            ("crlf", '{"uid":1114368,"color":"blue","sid":7,"login_token":"t1","reissued_token":"t2"}\r\n', 0),
            ("two_lines", '{"uid":1114368,"color":"blue","sid":7,"login_token":"t1","reissued_token":"t2"}\nextra\n', 0),
            ("malformed_json", '{"uid":1114368\n', 0),
            ("duplicate_key", '{"uid":1114368,"uid":1114368,"color":"blue","sid":7,"login_token":"t1","reissued_token":"t2"}\n', 0),
            ("extra_key", '{"uid":1114368,"color":"blue","sid":7,"login_token":"t1","reissued_token":"t2","x":1}\n', 0),
            ("wrong_uid", '{"uid":17,"color":"blue","sid":7,"login_token":"t1","reissued_token":"t2"}\n', 0),
            ("bool_uid", '{"uid":true,"color":"blue","sid":7,"login_token":"t1","reissued_token":"t2"}\n', 0),
            ("wrong_color", '{"uid":1114368,"color":"red","sid":7,"login_token":"t1","reissued_token":"t2"}\n', 0),
            ("wrong_sid", '{"uid":1114368,"color":"blue","sid":1,"login_token":"t1","reissued_token":"t2"}\n', 0),
            ("bool_sid", '{"uid":1114368,"color":"blue","sid":true,"login_token":"t1","reissued_token":"t2"}\n', 0),
            ("empty_login_token", '{"uid":1114368,"color":"blue","sid":7,"login_token":"  ","reissued_token":"t2"}\n', 0),
            ("newline_token", '{"uid":1114368,"color":"blue","sid":7,"login_token":"a\\nb","reissued_token":"t2"}\n', 0),
        )
        for name, payload, code in bad_payloads:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                janus_called = Path(tmp) / "janus.called"
                pkg = self._make_package(
                    tmp,
                    self._default_player_body(),
                    self._default_account_body(json_payload=payload, exit_code=code),
                    f"import pathlib\npathlib.Path({str(janus_called)!r}).write_text('yes', encoding='utf-8')\n",
                )
                res = self._run_cli(pkg, "--sid")
                self.assertNotEqual(res.returncode, 0, name)
                self.assertNotIn("SID_OK", res.stdout, name)
                self.assertNotIn("login_token", res.stdout, name)
                self.assertNotIn("login_token", res.stderr, name)
                self.assertFalse(janus_called.exists(), name)

    def test_detects_and_scrubs_secret_leaks_from_children(self):
        cases = (
            ("lares_stderr_leaks_key", "lares_key"),
            ("lares_stderr_leaks_token", "lares_tok"),
            ("janus_stdout_leaks_token", "janus_out"),
            ("janus_stderr_leaks_key", "janus_err"),
        )
        for name, mode in cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                key_file = Path(tmp) / "key.txt"
                if mode == "lares_key":
                    acc = (
                        self._default_account_body(key_out_file=key_file).replace(
                            "sys.exit(0)",
                            "sys.stderr.write('leak ' + key + '\\n')\nsys.exit(0)",
                        )
                    )
                    jan = self._default_janus_body()
                elif mode == "lares_tok":
                    acc = self._default_account_body(
                        key_out_file=key_file,
                        stderr=f"leak {self.LOGIN_TOKEN}\n",
                    )
                    jan = self._default_janus_body()
                elif mode == "janus_out":
                    acc = self._default_account_body(key_out_file=key_file)
                    jan = self._default_janus_body(
                        stdout_bytes=f"echo {self.REISSUED_TOKEN}\nSID_OK 7\n".encode("utf-8"),
                    )
                else:
                    acc = self._default_account_body(key_out_file=key_file)
                    jan = (
                        self._default_janus_body().replace(
                            "sys.exit(0)",
                            "sys.stderr.write('key=' + lines[0] + '\\n')\nsys.exit(0)",
                        )
                    )
                pkg = self._make_package(tmp, self._default_player_body(), acc, jan)
                res = self._run_cli(pkg, "--sid", "--verbose")
                self.assertNotEqual(res.returncode, 0, name)
                self.assertNotIn("SID_OK", res.stdout, name)
                key = key_file.read_text(encoding="utf-8")
                for secret in (key, self.LOGIN_TOKEN, self.REISSUED_TOKEN):
                    self.assertNotIn(secret, res.stdout, name)
                    self.assertNotIn(secret, res.stderr, name)

    def test_rejects_bad_janus_and_player_results(self):
        janus_cases = (
            ("janus_nonzero", b"SID_OK 7\n", "", 1),
            ("janus_panic", b"SID_OK 7\n", "panic: boom\n", 0),
            ("janus_wrong_sid", b"SID_OK 1\n", "", 0),
            ("janus_missing_marker", b"done\n", "", 0),
            ("janus_duplicate_marker", b"SID_OK 7\nSID_OK 7\n", "", 0),
            ("janus_suffixed_marker", b"SID_OK 7 extra\n", "", 0),
            ("janus_crlf", b"SID_OK 7\r\n", "", 0),
        )
        for name, out_bytes, err_text, code in janus_cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                pkg = self._make_package(
                    tmp,
                    self._default_player_body(),
                    self._default_account_body(),
                    self._default_janus_body(stdout_bytes=out_bytes, stderr=err_text, exit_code=code),
                )
                res = self._run_cli(pkg, "--sid")
                self.assertNotEqual(res.returncode, 0, name)
                self.assertNotIn("SID_OK", res.stdout, name)

        player_cases = (
            ("non_loopback_sid7", {"sid7_ready": "READY 192.0.2.9:9100 b\n"}),
            ("duplicate_addr", {"sid1_ready": "READY 127.0.0.1:43401 boot-sid-1\n"}),
            ("sid7_wrong_marker", {"sid7_final": "SID_SAVED 1\n"}),
            ("sid7_extra_line", {"sid7_final": "SID_SAVED 7\nextra\n"}),
            ("sid7_nonzero", {"sid7_exit": 1}),
            ("sid7_panic", {"sid7_stderr": "panic: p7\n"}),
            ("sid1_wrong_marker", {"sid1_final": "SID_SAVED 1\n"}),
            ("sid1_wrong_sid", {"sid1_final": "SID_REJECTED 7\n"}),
            ("sid1_nonzero", {"sid1_exit": 1}),
            ("sid1_panic", {"sid1_stderr": "panic: p1\n"}),
        )
        for name, kwargs in player_cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                pkg = self._make_package(
                    tmp,
                    self._default_player_body(**kwargs),
                    self._default_account_body(),
                    self._default_janus_body(),
                )
                res = self._run_cli(pkg, "--sid")
                self.assertNotEqual(res.returncode, 0, name)
                self.assertNotIn("SID_OK", res.stdout, name)

    def test_timeout_cleans_up_both_players_and_missing_or_conflicting_args_fail(self):
        with tempfile.TemporaryDirectory() as tmp:
            pid_dir = Path(tmp) / "pids"
            pid_dir.mkdir()
            hanging_janus = "import time\ntime.sleep(30)\n"
            pkg = self._make_package(
                tmp,
                self._default_player_body(pid_dir=pid_dir),
                self._default_account_body(),
                hanging_janus,
            )
            buf = io.StringIO()
            with redirect_stdout(buf), self.assertRaises(TimeoutError):
                run.run_sid(False, root=pkg, ready_timeout=5, account_timeout=5, janus_timeout=0.3, shutdown_timeout=2)
            self.assertNotIn("SID_OK", buf.getvalue())
            for name in ("player-7.pid", "player-1.pid"):
                pid_file = pid_dir / name
                self.assertTrue(pid_file.exists(), name)
                pid = int(pid_file.read_text(encoding="utf-8"))
                with self.assertRaises(ProcessLookupError):
                    os.kill(pid, 0)

        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            shutil.copy(ROOMDEMO_DIR / "run.py", pkg / "run.py")
            res = self._run_cli(pkg, "--sid")
            self.assertNotEqual(res.returncode, 0)
            self.assertNotIn("SID_OK", res.stdout)

            for conflict in (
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
                ("--service", "service.json"),
                ("--inspect", "service.json"),
                ("extra",),
            ):
                with self.subTest(conflict=conflict):
                    bad = self._run_cli(pkg, "--sid", *conflict)
                    self.assertEqual(bad.returncode, 2)
                    self.assertEqual(bad.stdout, "")

    def test_never_echoes_unparsed_account_tickets_on_nonzero_bad_json_or_timeout(self):
        # 1) Account nonzero exit & 2) Account bad JSON — both default and --verbose.
        for case_name, payload, exit_code, expected_stage, sim_ticket in (
            (
                "account_nonzero",
                '{"uid":1114368,"color":"blue","sid":7,"login_token":"SIM-OUT-NONZERO","reissued_token":"SIM-OUT-NONZERO-2"}\n',
                1,
                "stage=account_issue",
                "SIM-UNPARSED-TICKET-NONZERO",
            ),
            (
                "account_bad_json",
                '{"uid":1114368,"broken":"SIM-OUT-BADJSON"\n',
                0,
                "stage=account_parse",
                "SIM-UNPARSED-TICKET-BADJSON",
            ),
        ):
            for verbose_flag in ((), ("--verbose",)):
                with self.subTest(case=case_name, verbose=bool(verbose_flag)), tempfile.TemporaryDirectory() as tmp:
                    janus_called = Path(tmp) / "janus.called"
                    pid_dir = Path(tmp) / "pids"
                    pid_dir.mkdir()
                    pkg_dir = Path(tmp) / "pkg"
                    pkg_dir.mkdir()
                    pkg = self._make_package(
                        pkg_dir,
                        self._default_player_body(
                            pid_dir=pid_dir,
                            sid7_stderr="SIM-P7-RAW-STDERR\n",
                            sid1_stderr="SIM-P1-RAW-STDERR\n",
                        ),
                        self._default_account_body(
                            json_payload=payload,
                            stderr=f"account debug ticket={sim_ticket}\n",
                            exit_code=exit_code,
                        ),
                        f"import pathlib\npathlib.Path({str(janus_called)!r}).write_text('yes', encoding='utf-8')\n",
                    )
                    res = self._run_cli(pkg, "--sid", *verbose_flag)
                    self.assertNotEqual(res.returncode, 0)
                    self.assertNotIn("SID_OK", res.stdout)
                    self.assertIn(expected_stage, res.stderr)
                    self.assertFalse(janus_called.exists())
                    for forbidden in (
                        sim_ticket,
                        "SIM-OUT-NONZERO",
                        "SIM-OUT-BADJSON",
                        "SIM-P7-RAW-STDERR",
                        "SIM-P1-RAW-STDERR",
                        "account debug",
                    ):
                        self.assertNotIn(forbidden, res.stdout)
                        self.assertNotIn(forbidden, res.stderr)
                    for name in ("player-7.pid", "player-1.pid"):
                        pid = int((pid_dir / name).read_text(encoding="utf-8"))
                        with self.assertRaises(ProcessLookupError):
                            os.kill(pid, 0)

        # 3) Account timeout — simulated ticket flushed to stderr must never echo; all children reaped.
        sim_timeout_ticket = "SIM-UNPARSED-TICKET-TIMEOUT"
        for verbose in (False, True):
            with self.subTest(case="account_timeout", verbose=verbose), tempfile.TemporaryDirectory() as tmp:
                pid_dir = Path(tmp) / "pids"
                pid_dir.mkdir()
                pkg_dir = Path(tmp) / "pkg"
                pkg_dir.mkdir()
                acc_pid_file = pid_dir / "account.pid"
                hanging_account = (
                    "import os, sys, time\n"
                    f"with open({str(acc_pid_file)!r}, 'w', encoding='utf-8') as f:\n"
                    "    f.write(str(os.getpid()))\n"
                    f"sys.stderr.write('timeout leak {sim_timeout_ticket}\\n')\n"
                    "sys.stderr.flush()\n"
                    "time.sleep(30)\n"
                )
                pkg = self._make_package(
                    pkg_dir,
                    self._default_player_body(
                        pid_dir=pid_dir,
                        sid7_stderr="SIM-P7-TIMEOUT-STDERR\n",
                        sid1_stderr="SIM-P1-TIMEOUT-STDERR\n",
                    ),
                    hanging_account,
                    self._default_janus_body(),
                )
                out_buf = io.StringIO()
                err_buf = io.StringIO()
                with redirect_stdout(out_buf), redirect_stderr(err_buf), self.assertRaises(TimeoutError) as ctx:
                    run.run_sid(
                        verbose,
                        root=pkg,
                        ready_timeout=5,
                        account_timeout=1.0,
                        janus_timeout=5,
                        shutdown_timeout=2,
                    )
                self.assertIn("stage=account_issue", str(ctx.exception))
                combined = out_buf.getvalue() + err_buf.getvalue() + str(ctx.exception)
                for forbidden in (
                    "SID_OK",
                    sim_timeout_ticket,
                    "timeout leak",
                    "SIM-P7-TIMEOUT-STDERR",
                    "SIM-P1-TIMEOUT-STDERR",
                ):
                    self.assertNotIn(forbidden, combined)
                if verbose:
                    self.assertIn("sid stage=account_issue failed", err_buf.getvalue())
                for name in ("account.pid", "player-7.pid", "player-1.pid"):
                    pid_file = pid_dir / name
                    self.assertTrue(pid_file.exists(), name)
                    pid = int(pid_file.read_text(encoding="utf-8"))
                    with self.assertRaises(ProcessLookupError):
                        os.kill(pid, 0)

    def test_adjacent_verbose_and_gateway_or_player_failures_never_echo_raw_child_output(self):
        # Happy path with --verbose: none of the four children's raw stderr is echoed; only fixed stage lines.
        with tempfile.TemporaryDirectory() as tmp:
            pkg_dir = Path(tmp) / "pkg"
            pkg_dir.mkdir()
            pkg = self._make_package(
                pkg_dir,
                self._default_player_body(
                    sid7_stderr="RAW-P7-VERBOSE-SECRET\n",
                    sid1_stderr="RAW-P1-VERBOSE-SECRET\n",
                ),
                self._default_account_body(stderr="RAW-ACCOUNT-VERBOSE-SECRET\n"),
                self._default_janus_body(stderr="RAW-JANUS-VERBOSE-SECRET\n"),
            )
            res = self._run_cli(pkg, "--sid", "--verbose")
            self.assertEqual(res.returncode, 0, res.stderr)
            check.verify_sid_demo_output(res.stdout, res.stderr, res.returncode)
            self.assertEqual(
                res.stderr.splitlines(),
                [
                    "sid stage=player7_ready ok",
                    "sid stage=player1_ready ok",
                    "sid stage=account_issue ok",
                    "sid stage=janus_sid ok",
                    "sid stage=player7_stop ok",
                    "sid stage=player1_stop ok",
                ],
            )
            for raw_marker in (
                "RAW-P7-VERBOSE-SECRET",
                "RAW-P1-VERBOSE-SECRET",
                "RAW-ACCOUNT-VERBOSE-SECRET",
                "RAW-JANUS-VERBOSE-SECRET",
            ):
                self.assertNotIn(raw_marker, res.stdout)
                self.assertNotIn(raw_marker, res.stderr)

        # Gateway failure (stdout + stderr contain unknown ticket) & timeout never echo raw output.
        for verbose_flag in ((), ("--verbose",)):
            with self.subTest(case="janus_failure", verbose=bool(verbose_flag)), tempfile.TemporaryDirectory() as tmp:
                pkg_dir = Path(tmp) / "pkg"
                pkg_dir.mkdir()
                pkg = self._make_package(
                    pkg_dir,
                    self._default_player_body(sid7_stderr="RAW-P7-ON-JANUS-FAIL\n"),
                    self._default_account_body(stderr="RAW-ACC-ON-JANUS-FAIL\n"),
                    self._default_janus_body(
                        stdout_bytes=b"RAW-JANUS-OUT-TICKET\n",
                        stderr="RAW-JANUS-ERR-TICKET\n",
                        exit_code=1,
                    ),
                )
                res = self._run_cli(pkg, "--sid", *verbose_flag)
                self.assertNotEqual(res.returncode, 0)
                self.assertNotIn("SID_OK", res.stdout)
                self.assertIn("stage=janus_sid", res.stderr)
                for forbidden in (
                    "RAW-JANUS-OUT-TICKET",
                    "RAW-JANUS-ERR-TICKET",
                    "RAW-ACC-ON-JANUS-FAIL",
                    "RAW-P7-ON-JANUS-FAIL",
                ):
                    self.assertNotIn(forbidden, res.stdout)
                    self.assertNotIn(forbidden, res.stderr)

        # Player bad READY (addr contains secret) & player stop failure never echo raw child output.
        for case_name, player_kwargs, expected_stage, forbidden_marker in (
            (
                "player7_bad_ready",
                {"sid7_ready": "READY RAW-READY-SECRET-TOKEN boot\n", "sid7_stderr": "RAW-P7-READY-ERR\n"},
                "stage=player7_ready",
                "RAW-READY-SECRET-TOKEN",
            ),
            (
                "player7_stop_fail",
                {"sid7_final": "RAW-P7-STOP-OUT-SECRET\n", "sid7_stderr": "RAW-P7-STOP-ERR-SECRET\n", "sid7_exit": 1},
                "stage=player7_stop",
                "RAW-P7-STOP-ERR-SECRET",
            ),
            (
                "player1_stop_fail",
                {"sid1_final": "RAW-P1-STOP-OUT-SECRET\n", "sid1_stderr": "RAW-P1-STOP-ERR-SECRET\n", "sid1_exit": 1},
                "stage=player1_stop",
                "RAW-P1-STOP-ERR-SECRET",
            ),
        ):
            for verbose_flag in ((), ("--verbose",)):
                with self.subTest(case=case_name, verbose=bool(verbose_flag)), tempfile.TemporaryDirectory() as tmp:
                    pkg_dir = Path(tmp) / "pkg"
                    pkg_dir.mkdir()
                    pkg = self._make_package(
                        pkg_dir,
                        self._default_player_body(**player_kwargs),
                        self._default_account_body(stderr="RAW-ACC-ON-PLAYER-FAIL\n"),
                        self._default_janus_body(stderr="RAW-JANUS-ON-PLAYER-FAIL\n"),
                    )
                    res = self._run_cli(pkg, "--sid", *verbose_flag)
                    self.assertNotEqual(res.returncode, 0)
                    self.assertIn(expected_stage, res.stderr)
                    for forbidden in (
                        "SID_OK",
                        forbidden_marker,
                        "RAW-P7-READY-ERR",
                        "RAW-P7-STOP-OUT-SECRET",
                        "RAW-P1-STOP-OUT-SECRET",
                        "RAW-ACC-ON-PLAYER-FAIL",
                        "RAW-JANUS-ON-PLAYER-FAIL",
                    ):
                        self.assertNotIn(forbidden, res.stdout)
                        self.assertNotIn(forbidden, res.stderr)


class RunMultiSidOrchestrationTests(unittest.TestCase):
    LOGIN_TOKEN_1 = "MULTI-SID-LOGIN-1-SECRET"
    REISSUED_TOKEN_1 = "MULTI-SID-REISSUED-1-SECRET"
    LOGIN_TOKEN_7 = "MULTI-SID-LOGIN-7-SECRET"
    REISSUED_TOKEN_7 = "MULTI-SID-REISSUED-7-SECRET"

    def _default_player_body(
        self,
        *,
        trace_file=None,
        pid_dir=None,
        sid1_ready="READY 127.0.0.1:44401 boot-msid-1\n",
        sid7_ready="READY 127.0.0.1:44407 boot-msid-7\n",
        sid1_final="SID 1 saved NovaOne\nMULTI_SID_SAVED 1\n",
        sid7_final="SID 7 saved NovaSeven zero extra activation\nMULTI_SID_SAVED 7\n",
        sid1_exit=0,
        sid7_exit=0,
        sid1_stderr="",
        sid7_stderr="",
    ):
        if trace_file is not None:
            trace_stmt = (
                f"trace = pathlib.Path({str(trace_file)!r})\n"
                "def log(msg):\n"
                "    with trace.open('a', encoding='utf-8') as f:\n"
                "        f.write(msg + '\\n')\n"
            )
        else:
            trace_stmt = "def log(msg):\n    pass\n"
        pid_stmt = ""
        if pid_dir is not None:
            pid_stmt = (
                f"pathlib.Path({str(pid_dir)!r}, f'player-{{sid}}.pid').write_text(str(os.getpid()), encoding='utf-8')\n"
            )
        return (
            "import os, pathlib, sys\n"
            "assert sys.argv[1:] == ['--multi-sid'], sys.argv\n"
            "assert os.environ.get('PANTHEON_MULTI_SID') == '1', os.environ.get('PANTHEON_MULTI_SID')\n"
            "assert 'PANTHEON_PROFILE_TARGETS' not in os.environ, os.environ.get('PANTHEON_PROFILE_TARGETS')\n"
            "sid = os.environ.get('PANTHEON_SID')\n"
            "assert sid in ('1', '7'), repr(sid)\n"
            + trace_stmt
            + pid_stmt
            + "if sid == '1':\n"
            + "    assert 'PANTHEON_PROFILE_SOURCES' not in os.environ, os.environ.get('PANTHEON_PROFILE_SOURCES')\n"
            + "    log('player1:ready')\n"
            + f"    sys.stdout.write({sid1_ready!r})\n"
            + "    sys.stdout.flush()\n"
            + "    line = sys.stdin.readline()\n"
            + "    assert line == 'STOP\\n', repr(line)\n"
            + "    log('player1:stop')\n"
            + f"    if {sid1_stderr!r}:\n"
            + f"        sys.stderr.write({sid1_stderr!r})\n"
            + f"    sys.stdout.write({sid1_final!r})\n"
            + "    sys.stdout.flush()\n"
            + f"    sys.exit({sid1_exit})\n"
            + "else:\n"
            + "    assert os.environ.get('PANTHEON_PROFILE_SOURCES') == '1', os.environ.get('PANTHEON_PROFILE_SOURCES')\n"
            + "    log('player7:ready')\n"
            + f"    sys.stdout.write({sid7_ready!r})\n"
            + "    sys.stdout.flush()\n"
            + "    line = sys.stdin.readline()\n"
            + "    assert line == 'STOP\\n', repr(line)\n"
            + "    log('player7:stop')\n"
            + f"    if {sid7_stderr!r}:\n"
            + f"        sys.stderr.write({sid7_stderr!r})\n"
            + f"    sys.stdout.write({sid7_final!r})\n"
            + "    sys.stdout.flush()\n"
            + f"    sys.exit({sid7_exit})\n"
        )

    def _default_account_payload(self):
        return (
            '{"uid":1114368,"color":"blue","sid":1,'
            f'"login_token":"{self.LOGIN_TOKEN_1}","reissued_token":"{self.REISSUED_TOKEN_1}"'
            '}\n'
            '{"uid":1114368,"color":"blue","sid":7,'
            f'"login_token":"{self.LOGIN_TOKEN_7}","reissued_token":"{self.REISSUED_TOKEN_7}"'
            '}\n'
        )

    def _default_account_body(self, trace_file=None, key_out_file=None, json_payload=None, stderr="", exit_code=0):
        if json_payload is None:
            json_payload = self._default_account_payload()
        trace_stmt = (
            f"with pathlib.Path({str(trace_file)!r}).open('a', encoding='utf-8') as f:\n    f.write('lares:ok\\n')\n"
            if trace_file is not None else ""
        )
        key_stmt = (
            f"pathlib.Path({str(key_out_file)!r}).write_text(key, encoding='utf-8')\n"
            if key_out_file is not None else ""
        )
        return (
            "import os, pathlib, re, sys\n"
            "assert sys.argv[1:] == ['--multi-sid'], sys.argv\n"
            "for forbidden_env in ('PANTHEON_SID', 'PANTHEON_MULTI_SID', 'PANTHEON_PROFILE_SOURCES', 'PANTHEON_PROFILE_TARGETS'):\n"
            "    assert forbidden_env not in os.environ, (forbidden_env, os.environ.get(forbidden_env))\n"
            "raw = sys.stdin.buffer.read()\n"
            "assert raw.endswith(b'\\n') and raw.count(b'\\n') == 1 and b'\\r' not in raw, repr(raw)\n"
            "key = raw[:-1].decode('ascii')\n"
            "assert re.fullmatch(r'[0-9a-f]{32}', key), repr(key)\n"
            "for v in os.environ.values():\n"
            "    assert key not in v\n"
            + key_stmt
            + trace_stmt
            + f"if {stderr!r}:\n"
            + f"    sys.stderr.write({stderr!r})\n"
            + f"sys.stdout.buffer.write({json_payload.encode('utf-8')!r})\n"
            + "sys.stdout.buffer.flush()\n"
            + f"sys.exit({exit_code})\n"
        )

    def _default_janus_body(
        self,
        trace_file=None,
        expected_key_file=None,
        expected_json_lines=None,
        stdout_bytes=b"SID 1 NovaOne & SID 7 NovaSeven dual-online + 1->7 read + 7->1 reject verified\nMULTI_SID_OK 1 7\n",
        stderr="",
        exit_code=0,
    ):
        trace_stmt = (
            f"with pathlib.Path({str(trace_file)!r}).open('a', encoding='utf-8') as f:\n    f.write('janus:ok\\n')\n"
            if trace_file is not None else ""
        )
        key_check = ""
        if expected_key_file is not None:
            key_check = (
                f"want_key = pathlib.Path({str(expected_key_file)!r}).read_text(encoding='utf-8')\n"
                "assert lines[0] == want_key, (lines[0], want_key)\n"
            )
        json_check = ""
        if expected_json_lines is not None:
            json_check = (
                f"assert lines[1] == {expected_json_lines[0]!r}, repr(lines[1])\n"
                f"assert lines[2] == {expected_json_lines[1]!r}, repr(lines[2])\n"
            )
        return (
            "import os, pathlib, re, sys\n"
            "assert sys.argv[1:] == [\n"
            "    '--multi-sid', '--addr', '127.0.0.1:44401', '--boot', 'boot-msid-1',\n"
            "    '--peer-addr', '127.0.0.1:44407', '--peer-boot', 'boot-msid-7',\n"
            "], sys.argv\n"
            "assert os.environ.get('PANTHEON_MULTI_SID') == '1', os.environ.get('PANTHEON_MULTI_SID')\n"
            "for forbidden_env in ('PANTHEON_SID', 'PANTHEON_PROFILE_SOURCES', 'PANTHEON_PROFILE_TARGETS'):\n"
            "    assert forbidden_env not in os.environ, (forbidden_env, os.environ.get(forbidden_env))\n"
            "raw = sys.stdin.buffer.read()\n"
            "assert raw.endswith(b'\\n') and b'\\r' not in raw, repr(raw)\n"
            "lines = raw[:-1].decode('utf-8').split('\\n')\n"
            "assert len(lines) == 3, repr(lines)\n"
            "assert re.fullmatch(r'[0-9a-f]{32}', lines[0]), repr(lines[0])\n"
            "for v in os.environ.values():\n"
            "    assert lines[0] not in v\n"
            "    assert lines[1] not in v\n"
            "    assert lines[2] not in v\n"
            + key_check
            + json_check
            + trace_stmt
            + f"if {stderr!r}:\n"
            + f"    sys.stderr.write({stderr!r})\n"
            + f"sys.stdout.buffer.write({stdout_bytes!r})\n"
            + "sys.stdout.buffer.flush()\n"
            + f"sys.exit({exit_code})\n"
        )

    def _make_package(self, tmp, player_body, account_body, janus_body):
        pkg = Path(tmp)
        shutil.copy(ROOMDEMO_DIR / "run.py", pkg / "run.py")
        _write_executable(pkg / "roma-player", f"#!{sys.executable}\n{player_body}")
        _write_executable(pkg / "lares-account", f"#!{sys.executable}\n{account_body}")
        _write_executable(pkg / "janus-room", f"#!{sys.executable}\n{janus_body}")
        return pkg

    def _run_cli(self, pkg, *extra_args, timeout=15):
        return check.run_subprocess(
            [sys.executable, "-I", str(pkg / "run.py"), *extra_args],
            cwd=str(pkg),
            env={
                "HOME": str(pkg),
                "PATH": "",
                "PANTHEON_SID": "invalid-parent",
                "PANTHEON_MULTI_SID": "0",
                "PANTHEON_PROFILE_SOURCES": "99",
                "PANTHEON_PROFILE_TARGETS": "99",
            },
            timeout=timeout,
        )

    def test_happy_path_cleans_env_pipes_key_and_two_verbatim_json_lines_and_stops_in_order(self):
        with tempfile.TemporaryDirectory() as tmp:
            trace = Path(tmp) / "trace.log"
            key_file = Path(tmp) / "key.txt"
            verbatim_1 = (
                '{"sid": 1, "uid": 1114368, "color": "blue", '
                f'"reissued_token": "{self.REISSUED_TOKEN_1}", "login_token": "{self.LOGIN_TOKEN_1}"'
                '}'
            )
            verbatim_7 = (
                '{"color": "blue", "sid": 7, "uid": 1114368, '
                f'"login_token": "{self.LOGIN_TOKEN_7}", "reissued_token": "{self.REISSUED_TOKEN_7}"'
                '}'
            )
            pkg_dir = Path(tmp) / "pkg"
            pkg_dir.mkdir()
            pkg = self._make_package(
                pkg_dir,
                self._default_player_body(trace_file=trace),
                self._default_account_body(
                    trace_file=trace,
                    key_out_file=key_file,
                    json_payload=f"{verbatim_1}\n{verbatim_7}\n",
                ),
                self._default_janus_body(
                    trace_file=trace,
                    expected_key_file=key_file,
                    expected_json_lines=(verbatim_1, verbatim_7),
                ),
            )
            before_files = set(os.listdir(pkg))
            res = self._run_cli(pkg, "--multi-sid")
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual(res.stderr, "")
            check.verify_multi_sid_demo_output(res.stdout, res.stderr, res.returncode)
            self.assertIn("SID 1 NovaOne & SID 7 NovaSeven dual-online", res.stdout)
            key = key_file.read_text(encoding="utf-8")
            for secret in (
                key,
                self.LOGIN_TOKEN_1,
                self.REISSUED_TOKEN_1,
                self.LOGIN_TOKEN_7,
                self.REISSUED_TOKEN_7,
                verbatim_1,
                verbatim_7,
            ):
                self.assertNotIn(secret, res.stdout)
                self.assertNotIn(secret, res.stderr)
            self.assertEqual(set(os.listdir(pkg)), before_files)
            events = trace.read_text(encoding="utf-8").splitlines()
            self.assertEqual(set(events[:2]), {"player1:ready", "player7:ready"})
            self.assertEqual(events[2:], ["lares:ok", "janus:ok", "player1:stop", "player7:stop"])

    def test_rejects_bad_lares_multi_sid_outputs_without_invoking_janus_or_leaking_secrets(self):
        line1 = '{"uid":1114368,"color":"blue","sid":1,"login_token":"t1a","reissued_token":"t1b"}'
        line7 = '{"uid":1114368,"color":"blue","sid":7,"login_token":"t7a","reissued_token":"t7b"}'
        bad_payloads = (
            ("empty", "", 0),
            ("nonzero", f"{line1}\n{line7}\n", 1),
            ("crlf", f"{line1}\r\n{line7}\r\n", 0),
            ("single_line", f"{line1}\n", 0),
            ("three_lines", f"{line1}\n{line7}\nextra\n", 0),
            ("reversed_sid_order", f"{line7}\n{line1}\n", 0),
            ("duplicate_sid1", f"{line1}\n{line1}\n", 0),
            ("duplicate_sid7", f"{line7}\n{line7}\n", 0),
            ("malformed_json_line2", f"{line1}\n" + '{"uid":1114368\n', 0),
            ("duplicate_key", '{"uid":1114368,"uid":1114368,"color":"blue","sid":1,"login_token":"a","reissued_token":"b"}\n' + f"{line7}\n", 0),
            ("extra_key", f"{line1}\n" + '{"uid":1114368,"color":"blue","sid":7,"login_token":"a","reissued_token":"b","x":1}\n', 0),
            ("wrong_uid_line2", f"{line1}\n" + '{"uid":17,"color":"blue","sid":7,"login_token":"a","reissued_token":"b"}\n', 0),
            ("bool_uid", '{"uid":true,"color":"blue","sid":1,"login_token":"a","reissued_token":"b"}\n' + f"{line7}\n", 0),
            ("wrong_color_line1", '{"uid":1114368,"color":"red","sid":1,"login_token":"a","reissued_token":"b"}\n' + f"{line7}\n", 0),
            ("bool_sid", f"{line1}\n" + '{"uid":1114368,"color":"blue","sid":true,"login_token":"a","reissued_token":"b"}\n', 0),
            ("empty_login_token", '{"uid":1114368,"color":"blue","sid":1,"login_token":"  ","reissued_token":"b"}\n' + f"{line7}\n", 0),
            ("newline_token", f"{line1}\n" + '{"uid":1114368,"color":"blue","sid":7,"login_token":"a","reissued_token":"x\\ny"}\n', 0),
        )
        for name, payload, code in bad_payloads:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                janus_called = Path(tmp) / "janus.called"
                pkg = self._make_package(
                    tmp,
                    self._default_player_body(),
                    self._default_account_body(json_payload=payload, exit_code=code),
                    f"import pathlib\npathlib.Path({str(janus_called)!r}).write_text('yes', encoding='utf-8')\n",
                )
                res = self._run_cli(pkg, "--multi-sid")
                self.assertNotEqual(res.returncode, 0, name)
                self.assertNotIn("MULTI_SID_OK", res.stdout, name)
                self.assertNotIn("login_token", res.stdout, name)
                self.assertNotIn("login_token", res.stderr, name)
                self.assertFalse(janus_called.exists(), name)

    def test_detects_and_scrubs_secret_leaks_from_children(self):
        cases = (
            ("lares_stderr_leaks_key", "lares_key"),
            ("lares_stderr_leaks_token7", "lares_tok7"),
            ("janus_stdout_leaks_token7", "janus_out"),
            ("janus_stderr_leaks_key", "janus_err"),
            ("player7_stdout_leaks_token1", "player7_out"),
        )
        for name, mode in cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                key_file = Path(tmp) / "key.txt"
                ply = self._default_player_body()
                acc = self._default_account_body(key_out_file=key_file)
                jan = self._default_janus_body()
                if mode == "lares_key":
                    acc = acc.replace("sys.exit(0)", "sys.stderr.write('leak ' + key + '\\n')\nsys.exit(0)")
                elif mode == "lares_tok7":
                    acc = self._default_account_body(key_out_file=key_file, stderr=f"leak {self.LOGIN_TOKEN_7}\n")
                elif mode == "janus_out":
                    jan = self._default_janus_body(
                        stdout_bytes=f"echo {self.REISSUED_TOKEN_7}\nMULTI_SID_OK 1 7\n".encode("utf-8"),
                    )
                elif mode == "janus_err":
                    jan = jan.replace("sys.exit(0)", "sys.stderr.write('key=' + lines[0] + '\\n')\nsys.exit(0)")
                else:
                    ply = self._default_player_body(
                        sid7_final=f"leak {self.LOGIN_TOKEN_1}\nMULTI_SID_SAVED 7\n",
                    )
                pkg = self._make_package(tmp, ply, acc, jan)
                res = self._run_cli(pkg, "--multi-sid", "--verbose")
                self.assertNotEqual(res.returncode, 0, name)
                self.assertNotIn("MULTI_SID_OK", res.stdout, name)
                key = key_file.read_text(encoding="utf-8")
                for secret in (
                    key,
                    self.LOGIN_TOKEN_1,
                    self.REISSUED_TOKEN_1,
                    self.LOGIN_TOKEN_7,
                    self.REISSUED_TOKEN_7,
                ):
                    self.assertNotIn(secret, res.stdout, name)
                    self.assertNotIn(secret, res.stderr, name)

    def test_rejects_bad_janus_and_player_results(self):
        janus_cases = (
            ("janus_nonzero", b"MULTI_SID_OK 1 7\n", "", 1),
            ("janus_panic", b"MULTI_SID_OK 1 7\n", "panic: boom\n", 0),
            ("janus_reversed_sids", b"MULTI_SID_OK 7 1\n", "", 0),
            ("janus_old_sid_marker", b"SID_OK 7\n", "", 0),
            ("janus_missing_marker", b"done\n", "", 0),
            ("janus_duplicate_marker", b"MULTI_SID_OK 1 7\nMULTI_SID_OK 1 7\n", "", 0),
            ("janus_suffixed_marker", b"MULTI_SID_OK 1 7 extra\n", "", 0),
            ("janus_crlf", b"MULTI_SID_OK 1 7\r\n", "", 0),
        )
        for name, out_bytes, err_text, code in janus_cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                pkg = self._make_package(
                    tmp,
                    self._default_player_body(),
                    self._default_account_body(),
                    self._default_janus_body(stdout_bytes=out_bytes, stderr=err_text, exit_code=code),
                )
                res = self._run_cli(pkg, "--multi-sid")
                self.assertNotEqual(res.returncode, 0, name)
                self.assertNotIn("MULTI_SID_OK", res.stdout, name)

        player_cases = (
            ("non_loopback_sid1", {"sid1_ready": "READY 192.0.2.9:9100 b\n"}),
            ("duplicate_addr", {"sid7_ready": "READY 127.0.0.1:44401 boot-msid-7\n"}),
            ("sid1_wrong_marker", {"sid1_final": "MULTI_SID_SAVED 7\n"}),
            ("sid1_old_marker", {"sid1_final": "SID_SAVED 1\n"}),
            ("sid1_extra_line", {"sid1_final": "MULTI_SID_SAVED 1\nextra\n"}),
            ("sid1_nonzero", {"sid1_exit": 1}),
            ("sid1_panic", {"sid1_stderr": "panic: p1\n"}),
            ("sid7_wrong_marker", {"sid7_final": "MULTI_SID_SAVED 1\n"}),
            ("sid7_nonzero", {"sid7_exit": 1}),
            ("sid7_panic", {"sid7_stderr": "panic: p7\n"}),
        )
        for name, kwargs in player_cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                pkg = self._make_package(
                    tmp,
                    self._default_player_body(**kwargs),
                    self._default_account_body(),
                    self._default_janus_body(),
                )
                res = self._run_cli(pkg, "--multi-sid")
                self.assertNotEqual(res.returncode, 0, name)
                self.assertNotIn("MULTI_SID_OK", res.stdout, name)

    def test_timeout_cleans_up_both_players_and_missing_or_conflicting_args_fail(self):
        with tempfile.TemporaryDirectory() as tmp:
            pid_dir = Path(tmp) / "pids"
            pid_dir.mkdir()
            hanging_janus = "import time\ntime.sleep(30)\n"
            pkg = self._make_package(
                tmp,
                self._default_player_body(pid_dir=pid_dir),
                self._default_account_body(),
                hanging_janus,
            )
            buf = io.StringIO()
            with redirect_stdout(buf), self.assertRaises(TimeoutError):
                run.run_multi_sid(
                    False,
                    root=pkg,
                    ready_timeout=5,
                    account_timeout=5,
                    janus_timeout=0.3,
                    shutdown_timeout=2,
                )
            self.assertNotIn("MULTI_SID_OK", buf.getvalue())
            for name in ("player-1.pid", "player-7.pid"):
                pid_file = pid_dir / name
                self.assertTrue(pid_file.exists(), name)
                pid = int(pid_file.read_text(encoding="utf-8"))
                with self.assertRaises(ProcessLookupError):
                    os.kill(pid, 0)

        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            shutil.copy(ROOMDEMO_DIR / "run.py", pkg / "run.py")
            res = self._run_cli(pkg, "--multi-sid")
            self.assertNotEqual(res.returncode, 0)
            self.assertNotIn("MULTI_SID_OK", res.stdout)

            for conflict in (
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
                ("--service", "service.json"),
                ("--inspect", "service.json"),
                ("extra",),
            ):
                with self.subTest(conflict=conflict):
                    bad = self._run_cli(pkg, "--multi-sid", *conflict)
                    self.assertEqual(bad.returncode, 2)
                    self.assertEqual(bad.stdout, "")

    def test_verbose_emits_stage_lines_only_and_never_echoes_raw_child_output(self):
        with tempfile.TemporaryDirectory() as tmp:
            pkg_dir = Path(tmp) / "pkg"
            pkg_dir.mkdir()
            pkg = self._make_package(
                pkg_dir,
                self._default_player_body(
                    sid1_stderr="RAW-MSID-P1-SECRET\n",
                    sid7_stderr="RAW-MSID-P7-SECRET\n",
                ),
                self._default_account_body(stderr="RAW-MSID-ACC-SECRET\n"),
                self._default_janus_body(stderr="RAW-MSID-JANUS-SECRET\n"),
            )
            res = self._run_cli(pkg, "--multi-sid", "--verbose")
            self.assertEqual(res.returncode, 0, res.stderr)
            check.verify_multi_sid_demo_output(res.stdout, res.stderr, res.returncode)
            self.assertEqual(
                res.stderr.splitlines(),
                [
                    "multi-sid stage=player1_ready ok",
                    "multi-sid stage=player7_ready ok",
                    "multi-sid stage=account_issue ok",
                    "multi-sid stage=janus_multi_sid ok",
                    "multi-sid stage=player1_stop ok",
                    "multi-sid stage=player7_stop ok",
                ],
            )
            for raw_marker in (
                "RAW-MSID-P1-SECRET",
                "RAW-MSID-P7-SECRET",
                "RAW-MSID-ACC-SECRET",
                "RAW-MSID-JANUS-SECRET",
            ):
                self.assertNotIn(raw_marker, res.stdout)
                self.assertNotIn(raw_marker, res.stderr)


if __name__ == "__main__":
    unittest.main()
