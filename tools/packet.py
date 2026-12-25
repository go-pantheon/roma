#!/usr/bin/env python3
"""Generate both packet bindings from the workspace schema, never api/client.

Run python3 -B roma/tools/packet.py from the workspace for packet changes.
Use --check to detect stale artifacts. For full client regeneration, use
--client janus or --client roma instead of the old client Buf invocation.
Tools: buf 1.76.0, protoc-gen-go 1.36.6, protoc-gen-validate 1.3.3,
protoc-gen-openapiv2 2.27.1. Put the plugins on PATH or set PROTOC_GEN_*.
"""

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

WORKSPACE = Path(__file__).resolve().parents[2]
ROOT = WORKSPACE / "api/api-client"
TEMPLATES = {"janus": "buf.gen.client.yaml", "roma": "buf/buf.gen.client.yaml"}
OUTPUTS = [WORKSPACE / app / "gen/api/client/packet" for app in TEMPLATES]


def plugin(name, *options):
    binary = os.environ.get("PROTOC_GEN_" + name.upper(), "protoc-gen-" + name)
    return {"local": binary, "out": "out", "opt": options}


def generate_client(app):
    # Buf cleans the output directory. Overlay the correct schema before Buf runs.
    repo = WORKSPACE / app
    with tempfile.TemporaryDirectory() as tmp:
        work = Path(tmp)
        shutil.copytree(repo / "api/client", work / "api/client",
                        ignore=shutil.ignore_patterns(".git"))
        shutil.copyfile(ROOT / "packet/packet.proto", work / "api/client/packet/packet.proto")
        shutil.copytree(repo / "third_party", work / "third_party")
        (work / "buf.yaml").write_text(
            "version: v2\nmodules:\n  - path: api/client\n  - path: third_party\n")
        subprocess.run(["buf", "generate", "--template", repo / TEMPLATES[app],
                        "--output", repo], cwd=work, check=True)


def generate(check):
    template = {"version": "v2", "plugins": [
        plugin("go", "paths=source_relative"),
        plugin("validate", "paths=source_relative", "lang=go"),
        plugin("openapiv2"),
    ]}
    stale = []
    with tempfile.TemporaryDirectory() as tmp:
        subprocess.run(["buf", "generate", "--path", "packet/packet.proto",
                        "--template", json.dumps(template), "--output", tmp],
                       cwd=ROOT, check=True)
        for name in ("packet.pb.go", "packet.pb.validate.go", "packet.swagger.json"):
            data = (Path(tmp) / "out/packet" / name).read_bytes()
            for target in OUTPUTS:
                path = target / name
                if path.is_file() and path.read_bytes() == data:
                    continue
                if check:
                    stale.append(str(path))
                else:
                    path.write_bytes(data)
    if stale:
        raise SystemExit("Stale packet bindings:\n" + "\n".join(stale))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--check", action="store_true")
    mode.add_argument("--client", choices=TEMPLATES, help="regenerate the entire client API")
    args = parser.parse_args()
    if args.client:
        generate_client(args.client)
    else:
        generate(args.check)
