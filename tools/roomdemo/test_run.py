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


if __name__ == "__main__":
    unittest.main()
