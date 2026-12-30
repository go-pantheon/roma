"""Unit and real-binary tests for roomdemo/startup/check.py (startup_check.py)."""
import io
from contextlib import redirect_stdout
import os
from pathlib import Path
import shutil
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


def _write_minimal_catalog(directory: Path):
    directory.mkdir(parents=True, exist_ok=True)
    (directory / "ResourceItem.json").write_text('[{"ID":1,"Max":100}]\n', encoding="utf-8")
    (directory / "RechargeProduct.json").write_text(
        '[{"ID":1,"Name":"Gift","ProductID":1,"Price":99,"Prize":{"1":100}}]\n',
        encoding="utf-8",
    )


def _write_stub_binary(
    directory: Path,
    name: str,
    *,
    leak: str = "",
    extra_stdout: str = "",
    exit_zero: bool = False,
    gamedata_symbol=None,
    help_includes_gamedata: bool = True,
    fail_bad_gamedata: bool = False,
    mercury_secret_before_catalog: bool = False,
):
    if gamedata_symbol is None:
        gamedata_symbol = name == "player"
    symbol_comment = (
        "# github.com/go-pantheon/roma/gamedata.Load\n" if gamedata_symbol else ""
    )
    help_text = (
        f"Usage of {name}:\\n  -conf string\\n  -gamedata string\\n"
        if help_includes_gamedata
        else f"Usage of {name}:\\n  -conf string\\n"
    )
    script = f"""#!{sys.executable}
{symbol_comment}import os
import sys
from pathlib import Path

args = sys.argv[1:]
if {name in ("room", "mercury")!r}:
    if len(args) == 1 and args[0] in ("-h", "--help"):
        sys.stderr.write("{help_text}")
        sys.exit(0)
conf = None
gamedata = None
i = 0
while i < len(args):
    a = args[i]
    if a == "-conf":
        if i + 1 >= len(args):
            sys.stderr.write("{name} startup failed stage=arguments\\n")
            sys.exit(2)
        conf = Path(args[i + 1])
        i += 2
    elif a == "-gamedata":
        if i + 1 >= len(args):
            sys.stderr.write("{name} startup failed stage=arguments\\n")
            sys.exit(2)
        gamedata = Path(args[i + 1])
        i += 2
    elif a == "init" and {name == "settle"!r}:
        i += 1
    else:
        sys.stderr.write("{name} startup failed stage=arguments\\n")
        sys.exit(2)
if {name == "room"!r} and os.environ.get("PANTHEON_SCHEMA_MODE") == "init":
    sys.stderr.write("room startup failed stage=mode\\n")
    sys.exit(1)
if {name == "settle"!r}:
    if len(args) < 3 or args[-1] != "init" or sys.stdin.read().strip() != "{{}}":
        sys.stderr.write("{name} startup failed stage=arguments\\n")
        sys.exit(2)
if {name == "mercury"!r}:
    if conf is None or not conf.is_dir() or not (conf / "config.yaml").is_file():
        stage = "config_load"
    else:
        body = (conf / "config.yaml").read_text(encoding="utf-8")
        if "broken: [" in body:
            stage = "config_load"
        elif 'label: "' in body:
            stage = "config_scan"
        elif (
            "account_aes_key:" not in body
            or "9223372036854775807" in body
            or "heartbeat_interval: 0s" in body
        ):
            stage = "config_required"
        elif {mercury_secret_before_catalog!r}:
            stage = "dependency_init"
        elif (
            gamedata is None
            or not (gamedata / "RechargeProduct.json").is_file()
            or '"Prize":{{}}' in (gamedata / "RechargeProduct.json").read_text(encoding="utf-8")
        ):
            stage = "catalog_load"
        else:
            stage = "dependency_init"
else:
    body = (conf / "config.yaml").read_text(encoding="utf-8")
    if "broken: [" in body:
        stage = "config_load"
    elif 'data: "' in body:
        stage = "config_scan"
    elif "endpoints:" in body and {name == "room"!r}:
        if {fail_bad_gamedata!r} and gamedata is not None and not (gamedata / "ResourceItem.json").is_file():
            stage = "dependency_init"
        else:
            stage = "schema_verify"
    else:
        stage = "config_required"
if {exit_zero!r}:
    sys.exit(0)
if {extra_stdout!r}:
    sys.stdout.write({extra_stdout!r})
sys.stderr.write(f"{name} startup failed stage={{stage}}{leak}\\n")
sys.exit(1)
"""
    _write_executable(directory / name, script)


class StartupCheckTests(unittest.TestCase):
    def test_accepts_all_eight_compliant_binaries(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            root = base / "startup"
            root.mkdir()
            _write_minimal_catalog(base / "catalog")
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
            _write_stub_binary(root, "player")
            _write_stub_binary(root, "room", exit_zero=True)
            with self.assertRaisesRegex(RuntimeError, "exited 0 unexpectedly"):
                startup_check.check_directory(root, targets=("room",))

    def test_rejects_room_gamedata_coupling_or_broken_positive_control(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_stub_binary(root, "player", gamedata_symbol=True)
            _write_stub_binary(root, "room", gamedata_symbol=True)
            with self.assertRaisesRegex(RuntimeError, "forbidden gamedata symbol"):
                startup_check.check_directory(root, targets=("room",))

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_stub_binary(root, "player", gamedata_symbol=False)
            _write_stub_binary(root, "room", gamedata_symbol=False)
            with self.assertRaisesRegex(RuntimeError, "positive control failed"):
                startup_check.check_directory(root, targets=("room",))

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_stub_binary(root, "room", gamedata_symbol=False)
            with self.assertRaises(FileNotFoundError):
                startup_check.check_directory(root, targets=("room",))

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_stub_binary(root, "player", gamedata_symbol=True)
            _write_stub_binary(root, "room", help_includes_gamedata=False)
            with self.assertRaisesRegex(RuntimeError, "help missing '-gamedata'"):
                startup_check.check_directory(root, targets=("room",))

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_stub_binary(root, "player", gamedata_symbol=True)
            _write_stub_binary(root, "room", fail_bad_gamedata=True)
            with self.assertRaisesRegex(RuntimeError, "stage mismatch"):
                startup_check.check_directory(root, targets=("room",))

    def test_rejects_mercury_leaks_help_and_wrong_stage_order(self):
        # Unlisted arbitrary path suffix after valid stage=... must be rejected,
        # and the raised diagnostic must not echo the binary's tested output.
        arbitrary_suffix = " /var/private/unlisted-arbitrary-path"
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            root = base / "startup"
            root.mkdir()
            _write_minimal_catalog(base / "catalog")
            _write_stub_binary(root, "mercury", leak=arbitrary_suffix)
            with self.assertRaisesRegex(RuntimeError, "did not match exact fixed line") as ctx:
                startup_check.check_directory(root, targets=("mercury",))
            self.assertNotIn("unlisted-arbitrary-path", str(ctx.exception))
            self.assertNotIn("/var/private", str(ctx.exception))

        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            root = base / "startup"
            root.mkdir()
            _write_minimal_catalog(base / "catalog")
            _write_stub_binary(root, "mercury", leak=" R64-MERCURY-AES-SECRET")
            with self.assertRaisesRegex(RuntimeError, "did not match exact fixed line") as ctx:
                startup_check.check_directory(root, targets=("mercury",))
            self.assertNotIn("R64-MERCURY-AES-SECRET", str(ctx.exception))

        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            root = base / "startup"
            root.mkdir()
            _write_minimal_catalog(base / "catalog")
            _write_stub_binary(root, "mercury", extra_stdout="RAW-STDOUT-PAYLOAD\n")
            with self.assertRaisesRegex(RuntimeError, "wrote unexpected stdout") as ctx:
                startup_check.check_directory(root, targets=("mercury",))
            self.assertNotIn("RAW-STDOUT-PAYLOAD", str(ctx.exception))

        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            root = base / "startup"
            root.mkdir()
            _write_minimal_catalog(base / "catalog")
            _write_stub_binary(root, "mercury", help_includes_gamedata=False)
            with self.assertRaisesRegex(RuntimeError, "help missing '-gamedata'") as ctx:
                startup_check.check_directory(root, targets=("mercury",))
            self.assertNotIn("Usage of mercury:", str(ctx.exception))

        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            root = base / "startup"
            root.mkdir()
            _write_minimal_catalog(base / "catalog")
            _write_stub_binary(root, "mercury", mercury_secret_before_catalog=True)
            with self.assertRaisesRegex(RuntimeError, "did not match exact fixed line") as ctx:
                startup_check.check_directory(root, targets=("mercury",))
            self.assertNotIn("dependency_init", str(ctx.exception))

    def test_real_roma_formal_binaries(self):
        env = dict(os.environ, GOWORK="off", GOTOOLCHAIN="local", CGO_ENABLED="0")
        roma_targets = (
            ("./app/player/cmd/server", "player"),
            ("./app/room/cmd/server", "room"),
            ("./app/player/cmd/settle", "settle"),
            ("./app/broadcaster/cmd/server", "broadcaster"),
            ("./mercury/cmd", "mercury"),
        )
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            root = base / "startup"
            root.mkdir()
            shutil.copytree(ROMA / "gen/gamedata/json", base / "catalog")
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
                startup_check.check_directory(
                    root,
                    targets=("player", "room", "settle", "broadcaster", "mercury"),
                )
            lines = buf.getvalue().splitlines()
            self.assertEqual(lines[-1], "STARTUP_OK")
            self.assertEqual(
                lines[:-1],
                [
                    "startup ok: player",
                    "startup ok: room",
                    "startup ok: settle",
                    "startup ok: broadcaster",
                    "startup ok: mercury",
                ],
            )


if __name__ == "__main__":
    unittest.main()
