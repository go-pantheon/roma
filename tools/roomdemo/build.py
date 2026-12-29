"""Build a native, relocatable demo archive from sibling Janus, Lares, deploy and Roma sources."""
import argparse
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile

HERE = Path(__file__).resolve().parent
ROMA = HERE.parents[1]
REGISTRY_FILES = ("layout.py", "registration.py", "controller.py", "registry_demo.py")


def build(janus, lares, deploy, output):
    env = dict(os.environ, GOWORK="off", GOTOOLCHAIN="local", CGO_ENABLED="0")
    with tempfile.TemporaryDirectory() as tmp:
        package = Path(tmp) / "roomdemo"
        package.mkdir()
        for repo, source, name in [
            (ROMA, "./app/room/cmd/roomdemo", "roma-room"),
            (janus, "./app/gate/cmd/roomdemo", "janus-room"),
            (janus, "./app/gate/cmd/registration", "janus-registration"),
            (ROMA, "./app/player/cmd/playerdemo", "roma-player"),
            (janus, "./app/gate/cmd/playerdemo", "janus-player"),
            (ROMA, "./app/broadcaster/cmd/broadcastdemo", "roma-broadcast"),
            (ROMA, "./tools/roomdemo/service", "roma-service"),
            (ROMA, "./cmd/romaregistry", "roma-registry"),
            (lares, "./app/notice/cmd/noticedemo", "lares-notice"),
            (lares, "./app/notice/cmd/noticeschema", "lares-notice-schema"),
            (lares, "./cmd/laresregistry", "lares-registry"),
        ]:
            subprocess.run(
                ["go", "build", "-mod=readonly", "-trimpath", "-buildvcs=false",
                 "-o", package / name, source],
                cwd=repo, env=env, check=True,
            )
        for name in ["run.py", "README.md", "SERVICES.md", "service.example.json", "gateway.example.json"]:
            shutil.copyfile(HERE / name, package / name)
        catalog = package / "catalog"
        catalog.mkdir()
        for src in (ROMA / "gen/gamedata/json").glob("*.json"):
            shutil.copyfile(src, catalog / src.name)
        registry = package / "registry"
        registry.mkdir()
        for name in REGISTRY_FILES:
            src = deploy / name
            if not src.is_file():
                raise FileNotFoundError(f"missing registry file: {src}")
            shutil.copyfile(src, registry / name)
        with tarfile.open(output, "x:gz") as bundle:
            bundle.add(package, arcname=package.name)
    print(output.resolve())


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--janus", type=Path, default=ROMA.parent / "janus")
    parser.add_argument("--lares", type=Path, default=ROMA.parent / "lares")
    parser.add_argument("--deploy", type=Path, default=ROMA.parent / "deploy")
    parser.add_argument("output", type=Path, help="new .tar.gz file")
    args = parser.parse_args()
    build(args.janus, args.lares, args.deploy, args.output)
