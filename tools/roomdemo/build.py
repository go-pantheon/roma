"""Build a native, relocatable demo archive from sibling Janus, Lares, deploy and Roma sources."""
import argparse
import os
from pathlib import Path
import re
import shutil
import subprocess
import tarfile
import tempfile

HERE = Path(__file__).resolve().parent
ROMA = HERE.parents[1]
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
STARTUP_BINARIES = (
    ("roma", "./app/player/cmd/server", "player"),
    ("roma", "./app/room/cmd/server", "room"),
    ("roma", "./app/player/cmd/settle", "settle"),
    ("roma", "./app/broadcaster/cmd/server", "broadcaster"),
    ("janus", "./app/gate/cmd/server", "gate"),
    ("lares", "./app/account/cmd/server", "account"),
    ("lares", "./app/notice/cmd/server", "notice"),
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


def build(janus, lares, deploy, output):
    env = dict(os.environ, GOWORK="off", GOTOOLCHAIN="local", CGO_ENABLED="0")
    account_files = collect_tracked_account_files(lares)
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
        repo_map = {"roma": ROMA, "janus": janus, "lares": lares}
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
