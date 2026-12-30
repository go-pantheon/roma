"""Build a native, relocatable demo archive from sibling Janus, Lares, deploy, api-client and Roma sources."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tarfile
import tempfile

HERE = Path(__file__).resolve().parent
ROMA = HERE.parents[1]
ROOT_FILES = (
    "run.py",
    "check.py",
    "README.md",
    "SERVICES.md",
    "service.example.json",
    "gateway.example.json",
)
CONTRACT_FILES = (
    "packet/packet.proto",
    "module/modules.proto",
    "sequence/announcement.proto",
    "sequence/guild.proto",
    "docs/client-frames.json",
    "docs/client-frames.md",
)
_FRAME_KEYS = frozenset({"name", "kind", "valid", "packet_hex", "data_hex"})
_FRAME_KINDS = frozenset({"notice", "guild_request", "guild_reply"})
_LOWER_HEX = re.compile(r"^(?:[0-9a-f]{2})*$")
REGISTRY_FILES = (
    "layout.py",
    "registration.py",
    "controller.py",
    "registry_demo.py",
    "network.py",
    "inventory.py",
    "startup_targets.py",
    "startup.py",
    "apps.py",
    "config_check.py",
    "config_bundle.py",
)
STARTUP_CHECK_SOURCE = "startup_check.py"
DEMO_BINARIES = (
    ("roma", "./app/room/cmd/roomdemo", "roma-room"),
    ("janus", "./app/gate/cmd/roomdemo", "janus-room"),
    ("janus", "./app/gate/cmd/registration", "janus-registration"),
    ("roma", "./app/player/cmd/playerdemo", "roma-player"),
    ("janus", "./app/gate/cmd/playerdemo", "janus-player"),
    ("roma", "./app/broadcaster/cmd/broadcastdemo", "roma-broadcast"),
    ("roma", "./tools/roomdemo/service", "roma-service"),
    ("roma", "./cmd/romaregistry", "roma-registry"),
    ("lares", "./app/account/cmd/accountdemo", "lares-account"),
    ("lares", "./app/notice/cmd/noticedemo", "lares-notice"),
    ("lares", "./app/notice/cmd/noticeschema", "lares-notice-schema"),
    ("lares", "./cmd/laresregistry", "lares-registry"),
)
STARTUP_BINARIES = (
    ("roma", "./app/player/cmd/server", "player"),
    ("roma", "./app/room/cmd/server", "room"),
    ("roma", "./app/player/cmd/settle", "settle"),
    ("roma", "./app/broadcaster/cmd/server", "broadcaster"),
    ("janus", "./app/gate/cmd/server", "gate"),
    ("lares", "./app/account/cmd/server", "account"),
    ("lares", "./app/notice/cmd/server", "notice"),
    ("roma", "./mercury/cmd", "mercury"),
)
ACCOUNT_README = "app/account/README.md"
ACCOUNT_TEMPLATE_DIR = "app/account/configs.tmpl"
ACCOUNT_TEMPLATE_FILES = (
    f"{ACCOUNT_TEMPLATE_DIR}/config.yaml",
    f"{ACCOUNT_TEMPLATE_DIR}/registry.yaml",
    f"{ACCOUNT_TEMPLATE_DIR}/secret.yaml",
)
_SENSITIVE_KEYS = frozenset({
    "token_key",
    "session_key",
    "platform_key",
    "password",
    "secret",
    "app_secret",
    "source",
})
_REQUIRED_PLACEHOLDER_KEYS = frozenset({"token_key", "session_key", "platform_key"})
_YAML_KV = re.compile(r"^\s*([A-Za-z0-9_]+)\s*:\s*(.*)$")


def _strip_yaml_scalar(raw):
    value = raw.strip()
    if not value:
        return ""
    if value[0] in ("'", '"') and len(value) >= 2:
        quote = value[0]
        end = value.find(quote, 1)
        if end != -1:
            return value[1:end].strip()
    value = value.split("#", 1)[0].strip()
    return value.strip("'\"")


def _is_placeholder(value):
    return "${" in value or "{{" in value or ("<" in value and ">" in value)


def validate_safe_account_template(relpath, content):
    if "-----BEGIN " in content:
        raise ValueError(f"refusing PEM material in template: {relpath}")
    for lineno, line in enumerate(content.splitlines(), start=1):
        stripped = line.strip()
        if not stripped or stripped.startswith("#"):
            continue
        match = _YAML_KV.match(line)
        if match is None:
            continue
        key, raw_val = match.group(1), match.group(2)
        if key not in _SENSITIVE_KEYS:
            continue
        val = _strip_yaml_scalar(raw_val)
        if key in _REQUIRED_PLACEHOLDER_KEYS:
            if not val or not _is_placeholder(val):
                raise ValueError(f"template {relpath}:{lineno} key {key!r} must use a placeholder")
        elif val and not _is_placeholder(val):
            raise ValueError(f"template {relpath}:{lineno} key {key!r} contains a non-placeholder value")


def collect_tracked_account_files(lares):
    lares = Path(lares)
    expected = (ACCOUNT_README, *ACCOUNT_TEMPLATE_FILES)
    result = subprocess.run(
        ["git", "-C", str(lares), "ls-files", "-z", "--", ACCOUNT_README, ACCOUNT_TEMPLATE_DIR],
        capture_output=True,
        text=True,
        check=True,
    )
    tracked = sorted(p for p in result.stdout.split("\0") if p)
    if tracked != sorted(expected):
        raise ValueError(
            f"tracked account template set mismatch in {lares}: got {tracked!r}, want {sorted(expected)!r}"
        )
    files = []
    for rel in expected:
        src = lares / rel
        if not src.is_file() or src.is_symlink():
            raise FileNotFoundError(f"missing tracked account template file: {src}")
        text = src.read_text(encoding="utf-8")
        if rel.endswith((".yaml", ".yml")):
            validate_safe_account_template(rel, text)
        elif "-----BEGIN " in text:
            raise ValueError(f"refusing PEM material in {rel}")
        files.append((rel, src))
    return files


_TOP_LEVEL_FRAME_KEYS = frozenset({"version", "frames"})


def _reject_duplicate_json_keys(pairs):
    obj = {}
    for key, val in pairs:
        if key in obj:
            raise ValueError(f"duplicate JSON key: {key!r}")
        obj[key] = val
    return obj


def validate_client_frames_json(content):
    try:
        doc = json.loads(content, object_pairs_hook=_reject_duplicate_json_keys)
    except (json.JSONDecodeError, ValueError) as exc:
        raise ValueError(f"invalid docs/client-frames.json: {exc}") from exc
    if not isinstance(doc, dict) or set(doc.keys()) != _TOP_LEVEL_FRAME_KEYS:
        raise ValueError("docs/client-frames.json must have exact top-level keys version and frames")
    version = doc["version"]
    if type(version) is not int or version != 1:
        raise ValueError("docs/client-frames.json must have integer version=1")
    frames = doc["frames"]
    if not isinstance(frames, list) or not frames:
        raise ValueError("docs/client-frames.json must contain non-empty frames list")
    valid_notices = set()
    for idx, frame in enumerate(frames):
        if not isinstance(frame, dict) or set(frame.keys()) != _FRAME_KEYS:
            raise ValueError(f"docs/client-frames.json frame[{idx}] has invalid keys")
        if not isinstance(frame["name"], str) or not frame["name"]:
            raise ValueError(f"docs/client-frames.json frame[{idx}] has invalid name")
        if frame["kind"] not in _FRAME_KINDS:
            raise ValueError(f"docs/client-frames.json frame[{idx}] has invalid kind")
        if type(frame["valid"]) is not bool:
            raise ValueError(f"docs/client-frames.json frame[{idx}] has non-bool valid")
        pkt_hex = frame["packet_hex"]
        data_hex = frame["data_hex"]
        if not isinstance(pkt_hex, str) or not pkt_hex or not _LOWER_HEX.fullmatch(pkt_hex):
            raise ValueError(f"docs/client-frames.json frame[{idx}] has invalid packet_hex")
        if not isinstance(data_hex, str) or not _LOWER_HEX.fullmatch(data_hex):
            raise ValueError(f"docs/client-frames.json frame[{idx}] has invalid data_hex")
        if frame["kind"] == "notice" and frame["valid"]:
            valid_notices.add(pkt_hex)
    if len(valid_notices) < 2:
        raise ValueError("docs/client-frames.json must contain at least 2 distinct valid notice frames")


def collect_contract_files(api_client):
    api_client = Path(api_client)
    collected = []
    for rel in CONTRACT_FILES:
        src = api_client / rel
        if not src.is_file() or src.is_symlink():
            raise FileNotFoundError(f"missing authoritative contract file: {src}")
        raw = src.read_bytes()
        if rel == "docs/client-frames.json":
            validate_client_frames_json(raw.decode("utf-8"))
        digest = hashlib.sha256(raw).hexdigest()
        collected.append((rel, src, digest))
    return collected


def write_contract_bundle(api_client, dest_dir):
    dest_dir = Path(dest_dir)
    collected = collect_contract_files(api_client)
    dest_dir.mkdir(parents=True, exist_ok=True)
    lines = []
    for rel, src, digest in sorted(collected, key=lambda item: item[0]):
        dest = dest_dir / rel
        dest.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(src, dest)
        lines.append(f"{digest}  {rel}\n")
    (dest_dir / "SHA256SUMS").write_text("".join(lines), encoding="utf-8")


def build(janus, lares, deploy, output, api_client=None):
    if api_client is None:
        api_client = ROMA.parent / "api/api-client"
    env = dict(os.environ, GOWORK="off", GOTOOLCHAIN="local", CGO_ENABLED="0")
    account_files = collect_tracked_account_files(lares)
    collect_contract_files(api_client)
    with tempfile.TemporaryDirectory() as tmp:
        package = Path(tmp) / "roomdemo"
        package.mkdir()
        repo_map = {"roma": ROMA, "janus": janus, "lares": lares}
        for repo_key, source, name in DEMO_BINARIES:
            subprocess.run(
                ["go", "build", "-mod=readonly", "-trimpath", "-buildvcs=false",
                 "-o", package / name, source],
                cwd=repo_map[repo_key], env=env, check=True,
            )
        for name in ROOT_FILES:
            src = HERE / name
            if not src.is_file() or src.is_symlink():
                raise FileNotFoundError(f"missing roomdemo root file: {src}")
            shutil.copyfile(src, package / name)
        catalog = package / "catalog"
        catalog.mkdir()
        for src in (ROMA / "gen/gamedata/json").glob("*.json"):
            shutil.copyfile(src, catalog / src.name)
        registry = package / "registry"
        registry.mkdir()
        for name in REGISTRY_FILES:
            src = deploy / name
            if not src.is_file() or src.is_symlink():
                raise FileNotFoundError(f"missing registry file: {src}")
            shutil.copyfile(src, registry / name)
        account_root = package / "account"
        for rel, src in account_files:
            dest = account_root / Path(rel).relative_to("app/account")
            dest.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(src, dest)
        startup_dir = package / "startup"
        startup_dir.mkdir()
        for repo_key, source, name in STARTUP_BINARIES:
            subprocess.run(
                ["go", "build", "-mod=readonly", "-trimpath", "-buildvcs=false",
                 "-o", startup_dir / name, source],
                cwd=repo_map[repo_key], env=env, check=True,
            )
        startup_check_src = HERE / STARTUP_CHECK_SOURCE
        if not startup_check_src.is_file() or startup_check_src.is_symlink():
            raise FileNotFoundError(f"missing startup check script: {startup_check_src}")
        shutil.copyfile(startup_check_src, startup_dir / "check.py")
        write_contract_bundle(api_client, package / "contract")
        with tarfile.open(output, "x:gz") as bundle:
            bundle.add(package, arcname=package.name)
    print(output.resolve())


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--janus", type=Path, default=ROMA.parent / "janus")
    parser.add_argument("--lares", type=Path, default=ROMA.parent / "lares")
    parser.add_argument("--deploy", type=Path, default=ROMA.parent / "deploy")
    parser.add_argument("--api-client", type=Path, default=ROMA.parent / "api/api-client")
    parser.add_argument("output", type=Path, help="new .tar.gz file")
    args = parser.parse_args()
    build(args.janus, args.lares, args.deploy, args.output, api_client=args.api_client)
