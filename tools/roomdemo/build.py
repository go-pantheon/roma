"""Build a native, relocatable demo archive from sibling Janus and Roma sources."""
import argparse
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile

HERE = Path(__file__).resolve().parent
ROMA = HERE.parents[1]


def build(janus, output):
    env = dict(os.environ, GOWORK="off", GOTOOLCHAIN="local", CGO_ENABLED="0")
    with tempfile.TemporaryDirectory() as tmp:
        package = Path(tmp) / "roomdemo"
        package.mkdir()
        for repo, app, demo, name in [
            (ROMA, "room", "roomdemo", "roma-room"),
            (janus, "gate", "roomdemo", "janus-room"),
            (ROMA, "player", "playerdemo", "roma-player"),
            (janus, "gate", "playerdemo", "janus-player"),
            (ROMA, "broadcaster", "broadcastdemo", "roma-broadcast"),
        ]:
            subprocess.run(
                ["go", "build", "-mod=readonly", "-trimpath", "-buildvcs=false",
                 "-o", package / name, f"./app/{app}/cmd/{demo}"],
                cwd=repo, env=env, check=True,
            )
        for name in ["run.py", "README.md"]:
            shutil.copyfile(HERE / name, package / name)
        catalog = package / "catalog"
        catalog.mkdir()
        for src in (ROMA / "gen/gamedata/json").glob("*.json"):
            shutil.copyfile(src, catalog / src.name)
        with tarfile.open(output, "x:gz") as bundle:
            bundle.add(package, arcname=package.name)
    print(output.resolve())


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--janus", type=Path, default=ROMA.parent / "janus")
    parser.add_argument("output", type=Path, help="new .tar.gz file")
    args = parser.parse_args()
    build(args.janus, args.output)
