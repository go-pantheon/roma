"""Run the original Stop regression against Roma a7c1dea without changing the checkout."""
import json
from pathlib import Path
import subprocess
import tempfile

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[4]
BASE = "a7c1deaade5a3fb14bd69d8c38e693eaf8b9fa38"
CORE = "app/player/internal/core"
FILES = [CORE, "app/player/internal/client/self", "app/player/internal/app/user/gate/domain/user.go", "pkg/universe"]


def git(*args):
    return subprocess.check_output(["git", *args], cwd=ROOT)


with tempfile.TemporaryDirectory() as tmp:
    overlay = {}
    for name in git("ls-tree", "-r", "--name-only", BASE, "--", *FILES).decode().splitlines():
        if name.endswith(".go"):
            path = Path(tmp) / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(git("show", f"{BASE}:{name}"))
            overlay[str(ROOT / name)] = str(path)
    overlay[str(ROOT / CORE / "persister_test.go")] = str(HERE / "stop_before_d2_test.go")
    manifest = Path(tmp) / "overlay.json"
    manifest.write_text(json.dumps({"Replace": overlay}))
    result = subprocess.run(["go", "test", "-count=1", "-v", f"-overlay={manifest}",
                             "-run=^TestStopAfterTakeover$", f"./{CORE}"], cwd=ROOT)
    raise SystemExit(result.returncode)
