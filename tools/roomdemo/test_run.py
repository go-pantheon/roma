"""Unit tests for run.py --guild orchestration and strict validation."""
from contextlib import redirect_stdout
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
                ("--room", "72"),
                ("--idle",),
                ("--player",),
                ("--broadcast",),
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
                ("--room", "72"),
                ("--idle",),
                ("--player",),
                ("--player-idle",),
                ("--unlock",),
                ("--admin",),
                ("--inventory",),
                ("--broadcast",),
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


if __name__ == "__main__":
    unittest.main()
