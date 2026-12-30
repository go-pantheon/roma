#!/usr/bin/env python3
"""Generate contract client bindings from the workspace schema, never api/client.

Run python3 -B roma/tools/packet.py from the workspace for packet, module,
announcement, and guild sequence changes. Use --check to detect stale artifacts
across both apps. For full client regeneration, use --client janus or
--client roma instead of the old client Buf invocation.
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
CONTRACT_PROTOS = (
    ("packet/packet.proto", "packet", "packet"),
    ("module/modules.proto", "module", "modules"),
    ("sequence/announcement.proto", "sequence", "announcement"),
    ("sequence/guild.proto", "sequence", "guild"),
)
GENERATED_SUFFIXES = (".pb.go", ".pb.validate.go", ".swagger.json")


def plugin(name, *options):
    binary = os.environ.get("PROTOC_GEN_" + name.upper(), "protoc-gen-" + name)
    return {"local": binary, "out": "out", "opt": options}


def generate_client(app):
    # Buf cleans the output directory. Overlay the authoritative schemas before Buf runs.
    repo = WORKSPACE / app
    with tempfile.TemporaryDirectory() as tmp:
        work = Path(tmp)
        shutil.copytree(repo / "api/client", work / "api/client",
                        ignore=shutil.ignore_patterns(".git"))
        for proto_rel, _, _ in CONTRACT_PROTOS:
            dest = work / "api/client" / proto_rel
            dest.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(ROOT / proto_rel, dest)
        shutil.copytree(repo / "third_party", work / "third_party")
        (work / "buf.yaml").write_text(
            "version: v2\nmodules:\n  - path: api/client\n  - path: third_party\n")
        subprocess.run(["buf", "generate", "--template", repo / TEMPLATES[app],
                        "--output", repo], cwd=work, check=True)


def generate(check, targets=None):
    selected = tuple(targets) if targets else tuple(TEMPLATES)
    template = {"version": "v2", "plugins": [
        plugin("go", "paths=source_relative"),
        plugin("validate", "paths=source_relative", "lang=go"),
        plugin("openapiv2"),
    ]}
    cmd = ["buf", "generate"]
    for proto_rel, _, _ in CONTRACT_PROTOS:
        cmd.extend(["--path", proto_rel])
    stale = []
    with tempfile.TemporaryDirectory() as tmp:
        subprocess.run(
            [*cmd, "--template", json.dumps(template), "--output", tmp],
            cwd=ROOT, check=True,
        )
        for _, subdir, stem in CONTRACT_PROTOS:
            for suffix in GENERATED_SUFFIXES:
                name = stem + suffix
                data = (Path(tmp) / "out" / subdir / name).read_bytes()
                for app in selected:
                    path = WORKSPACE / app / "gen/api/client" / subdir / name
                    if path.is_file() and path.read_bytes() == data:
                        continue
                    if check:
                        stale.append(str(path))
                    else:
                        path.parent.mkdir(parents=True, exist_ok=True)
                        path.write_bytes(data)
    if stale:
        raise SystemExit("Stale contract bindings:\n" + "\n".join(stale))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--check", action="store_true")
    mode.add_argument("--client", choices=TEMPLATES, help="regenerate the entire client API")
    parser.add_argument("--target", choices=TEMPLATES, action="append",
                        help="limit incremental generate/check to selected app(s)")
    args = parser.parse_args()
    if args.client and args.target:
        parser.error("--target cannot be combined with --client")
    if args.client:
        generate_client(args.client)
    else:
        generate(args.check, args.target)
