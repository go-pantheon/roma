"""Unit and real-binary tests for roomdemo/startup/check.py (startup_check.py)."""
import io
from contextlib import redirect_stdout
import os
from pathlib import Path
import stat
import subprocess
import sys
import tempfile
import unittest

HERE = Path(__file__).resolve().parent
ROMA = HERE.parents[1]
sys.path.insert(0, str(HERE))
import startup_check


def _write_executable(path: Path, body: str):
    path.write_text(body, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR)


def _write_stub_binary(directory: Path, name: str, *, leak: str = "", exit_zero: bool = False):
    script = f"""#!{sys.executable}
import sys
from pathlib import Path

args = sys.argv[1:]
conf = None
for i, a in enumerate(args):
    if a == "-conf" and i + 1 < len(args):
        conf = Path(args[i + 1])
if {name == "settle"!r}:
    if len(args) < 3 or args[-1] != "init" or sys.stdin.read().strip() != "{{}}":
        sys.stderr.write("{name} startup failed stage=arguments\\n")
        sys.exit(2)
body = (conf / "config.yaml").read_text(encoding="utf-8")
if "broken: [" in body:
    stage = "config_load"
elif 'data: "' in body:
    stage = "config_scan"
else:
    stage = "config_required"
if {exit_zero!r}:
    sys.exit(0)
sys.stderr.write(f"{name} startup failed stage={{stage}}{leak}\\n")
sys.exit(1)
"""
    _write_executable(directory / name, script)


class StartupCheckTests(unittest.TestCase):
    def test_accepts_all_seven_compliant_binaries(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name in startup_check.ALL_TARGETS:
                _write_stub_binary(root, name)
            buf = io.StringIO()
            with redirect_stdout(buf):
                startup_check.check_directory(root)
            lines = buf.getvalue().splitlines()
            self.assertEqual(lines[-1], "STARTUP_OK")
            for name in startup_check.ALL_TARGETS:
                self.assertIn(f"startup ok: {name}", lines)

    def test_rejects_secret_leak_and_exit_zero(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_stub_binary(root, "player", leak=" R57-LOAD-SECRET-SENTINEL")
            with self.assertRaisesRegex(RuntimeError, "leaked forbidden token"):
                startup_check.check_directory(root, targets=("player",))

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_stub_binary(root, "room", exit_zero=True)
            with self.assertRaisesRegex(RuntimeError, "exited 0 unexpectedly"):
                startup_check.check_directory(root, targets=("room",))

    def test_real_roma_formal_binaries(self):
        env = dict(os.environ, GOWORK="off", GOTOOLCHAIN="local", CGO_ENABLED="0")
        roma_targets = (
            ("./app/player/cmd/server", "player"),
            ("./app/room/cmd/server", "room"),
            ("./app/player/cmd/settle", "settle"),
            ("./app/broadcaster/cmd/server", "broadcaster"),
        )
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for source, name in roma_targets:
                subprocess.run(
                    [
                        "go", "build", "-mod=readonly", "-trimpath", "-buildvcs=false",
                        "-o", str(root / name), source,
                    ],
                    cwd=ROMA,
                    env=env,
                    check=True,
                )
            buf = io.StringIO()
            with redirect_stdout(buf):
                startup_check.check_directory(root, targets=("player", "room", "settle", "broadcaster"))
            lines = buf.getvalue().splitlines()
            self.assertEqual(lines[-1], "STARTUP_OK")
            self.assertEqual(
                lines[:-1],
                [
                    "startup ok: player",
                    "startup ok: room",
                    "startup ok: settle",
                    "startup ok: broadcaster",
                ],
            )


if __name__ == "__main__":
    unittest.main()
