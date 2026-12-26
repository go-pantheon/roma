"""Run the original Stop regression against Roma a7c1dea without changing the checkout."""
import io
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[4]
BASE = "a7c1deaade5a3fb14bd69d8c38e693eaf8b9fa38"
CORE = "app/player/internal/core"


def extract(repo, revision, destination):
    archive = subprocess.check_output(["git", "archive", "--format=tar", revision], cwd=repo)
    with tarfile.open(fileobj=io.BytesIO(archive)) as tree:
        tree.extractall(destination, filter="data")


with tempfile.TemporaryDirectory() as tmp:
    tree = Path(tmp)
    extract(ROOT, BASE, tree)
    for module in ("fabrica-kit", "fabrica-net", "fabrica-util"):
        path = Path("deps") / module
        revision = subprocess.check_output(
            ["git", "rev-parse", f"{BASE}:{path}"], cwd=ROOT, text=True
        ).strip()
        extract(ROOT / path, revision, tree / path)

    shutil.copyfile(HERE / "stop_before_d2_test.go", tree / CORE / "stop_before_d2_test.go")
    result = subprocess.run(
        ["go", "test", "-count=1", "-v", "-run=^TestStopAfterTakeover$", f"./{CORE}"],
        cwd=tree, env={**os.environ, "GOWORK": "off"},
    )
    raise SystemExit(result.returncode)
