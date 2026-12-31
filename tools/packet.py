#!/usr/bin/env python3
"""Generate contract client and server bindings from workspace schemas, never submodules.

Run python3 -B roma/tools/packet.py from the workspace for incremental contract
bindings across api/api-client and api/api-server. Use --check to detect stale
artifacts across both apps. For full regeneration with clean: true, use
--client janus|roma or --server janus|roma instead of direct submodule Buf runs.
Tools: buf 1.76.0, protoc-gen-go 1.36.6, protoc-gen-go-grpc 1.5.1,
protoc-gen-validate 1.3.3, protoc-gen-openapiv2 2.27.1. Put the plugins on PATH
or set PROTOC_GEN_*.
"""

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

WORKSPACE = Path(__file__).resolve().parents[2]
APPS = ("janus", "roma")

CLIENT_ROOT = WORKSPACE / "api/api-client"
CLIENT_TEMPLATES = {"janus": "buf.gen.client.yaml", "roma": "buf/buf.gen.client.yaml"}
CLIENT_CONTRACT_PROTOS = (
    ("packet/packet.proto", "packet", "packet"),
    ("module/modules.proto", "module", "modules"),
    ("sequence/announcement.proto", "sequence", "announcement"),
    ("sequence/guild.proto", "sequence", "guild"),
    ("sequence/user.proto", "sequence", "user"),
    ("message/cross_server_profile.proto", "message", "cross_server_profile"),
    ("message/guild_service.proto", "message", "guild_service"),
)
CLIENT_GENERATED_SUFFIXES = (".pb.go", ".pb.validate.go", ".swagger.json")

SERVER_ROOT = WORKSPACE / "api/api-server"
SERVER_TEMPLATES = {"janus": "buf.gen.server.yaml", "roma": "buf/buf.gen.server.yaml"}
SERVER_CONTRACT_PROTOS = (
    ("player/intra/v1/cross_server_profile.proto", "player/intra/v1", "cross_server_profile"),
)
SERVER_GENERATED_SUFFIXES = (".pb.go", "_grpc.pb.go", ".pb.validate.go", ".swagger.json")


def plugin(name, *options):
    env_key = "PROTOC_GEN_" + name.upper().replace("-", "_")
    binary = os.environ.get(env_key, "protoc-gen-" + name)
    return {"local": binary, "out": "out", "opt": options}


def _generate_full(app, module_rel, root, templates, protos):
    # Buf cleans the output directory. Overlay the authoritative schemas before Buf runs.
    repo = WORKSPACE / app
    with tempfile.TemporaryDirectory() as tmp:
        work = Path(tmp)
        shutil.copytree(repo / module_rel, work / module_rel,
                        ignore=shutil.ignore_patterns(".git"))
        for proto_rel, _, _ in protos:
            dest = work / module_rel / proto_rel
            dest.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(root / proto_rel, dest)
        shutil.copytree(repo / "third_party", work / "third_party")
        (work / "buf.yaml").write_text(
            f"version: v2\nmodules:\n  - path: {module_rel}\n  - path: third_party\n")
        subprocess.run(["buf", "generate", "--template", repo / templates[app],
                        "--output", repo], cwd=work, check=True)


def generate_client(app):
    _generate_full(app, "api/client", CLIENT_ROOT, CLIENT_TEMPLATES, CLIENT_CONTRACT_PROTOS)


def generate_server(app):
    _generate_full(app, "api/server", SERVER_ROOT, SERVER_TEMPLATES, SERVER_CONTRACT_PROTOS)


def _generate_group(check, selected, root, gen_rel, protos, suffixes, plugins):
    template = {"version": "v2", "plugins": plugins}
    cmd = ["buf", "generate"]
    for proto_rel, _, _ in protos:
        cmd.extend(["--path", proto_rel])
    stale = []
    with tempfile.TemporaryDirectory() as tmp:
        subprocess.run(
            [*cmd, "--template", json.dumps(template), "--output", tmp],
            cwd=root, check=True,
        )
        for _, subdir, stem in protos:
            for suffix in suffixes:
                name = stem + suffix
                data = (Path(tmp) / "out" / subdir / name).read_bytes()
                for app in selected:
                    path = WORKSPACE / app / gen_rel / subdir / name
                    if path.is_file() and path.read_bytes() == data:
                        continue
                    if check:
                        stale.append(str(path))
                    else:
                        path.parent.mkdir(parents=True, exist_ok=True)
                        path.write_bytes(data)
    return stale


def _compare_proto_trees(source_root, target_root):
    mismatches = []
    source_files = sorted(
        p.relative_to(source_root)
        for p in source_root.rglob("*.proto")
        if ".git" not in p.parts
    )
    target_files = sorted(
        p.relative_to(target_root)
        for p in target_root.rglob("*.proto")
        if ".git" not in p.parts
    )
    source_set = set(source_files)
    target_set = set(target_files)
    for rel in sorted(source_set - target_set):
        mismatches.append(f"missing in {target_root}: {rel}")
    for rel in sorted(target_set - source_set):
        mismatches.append(f"unexpected in {target_root}: {rel}")
    for rel in sorted(source_set & target_set):
        if (source_root / rel).read_bytes() != (target_root / rel).read_bytes():
            mismatches.append(f"content mismatch {target_root / rel}")
    return mismatches


def check_submodules(selected):
    mismatches = []
    for app in selected:
        mismatches.extend(_compare_proto_trees(CLIENT_ROOT, WORKSPACE / app / "api/client"))
        mismatches.extend(_compare_proto_trees(SERVER_ROOT, WORKSPACE / app / "api/server"))
    if set(selected) == set(APPS):
        mismatches.extend(_compare_proto_trees(SERVER_ROOT, WORKSPACE / "lares/api/server"))
    if mismatches:
        raise SystemExit("Submodule proto mismatch:\n" + "\n".join(mismatches))


def generate(check, targets=None):
    selected = tuple(targets) if targets else APPS
    if check:
        check_submodules(selected)
    stale = []
    stale.extend(_generate_group(
        check, selected, CLIENT_ROOT, "gen/api/client",
        CLIENT_CONTRACT_PROTOS, CLIENT_GENERATED_SUFFIXES,
        [
            plugin("go", "paths=source_relative"),
            plugin("validate", "paths=source_relative", "lang=go"),
            plugin("openapiv2"),
        ],
    ))
    stale.extend(_generate_group(
        check, selected, SERVER_ROOT, "gen/api/server",
        SERVER_CONTRACT_PROTOS, SERVER_GENERATED_SUFFIXES,
        [
            plugin("go", "paths=source_relative"),
            plugin("go-grpc", "paths=source_relative"),
            plugin("validate", "paths=source_relative", "lang=go"),
            plugin("openapiv2"),
        ],
    ))
    if stale:
        raise SystemExit("Stale contract bindings:\n" + "\n".join(stale))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--check", action="store_true")
    mode.add_argument("--client", choices=APPS, help="regenerate the entire client API")
    mode.add_argument("--server", choices=APPS, help="regenerate the entire server API")
    parser.add_argument("--target", choices=APPS, action="append",
                        help="limit incremental generate/check to selected app(s)")
    args = parser.parse_args()
    if (args.client or args.server) and args.target:
        parser.error("--target cannot be combined with --client or --server")
    if args.client:
        generate_client(args.client)
    elif args.server:
        generate_server(args.server)
    else:
        generate(args.check, args.target)
