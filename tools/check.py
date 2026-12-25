#!/usr/bin/env python3
"""Run the module checks in a disposable copy of this checkout."""

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[1]
GO = "go1.27.5"
MODULES = ("fabrica-kit", "fabrica-net", "fabrica-util")


def run(*args, **kwargs):
    print("+", *args, flush=True)
    subprocess.run(args, check=True, **kwargs)


def tool(name, module):
    override = os.environ.get(name.upper().replace("-", "_") + "_BIN")
    if not override and os.environ.get("GITHUB_ACTIONS") == "true":
        return ["go", "run", module]
    binary = shutil.which(override or name)
    if not binary:
        raise SystemExit(f"Missing executable: {override or name}. No automatic install.")
    return [str(Path(binary).absolute())]


def check_format():
    files = []
    for parent, dirs, names in os.walk("."):
        if parent == "./vulcan/fixtures":
            dirs[:] = [name for name in dirs if name != "outputs"]
        dirs[:] = [d for d in dirs if not d.startswith(".") and
                   not (parent == "." and d in ("artifacts", "vendor", "deps", "api", "exceldata"))]
        files.extend(os.path.join(parent, f) for f in names if f.endswith(".go"))
    if not files:
        raise SystemExit("No Go files found")
    changed = subprocess.check_output(["gofmt", "-l", *sorted(files)], text=True)
    if changed:
        raise SystemExit("Unformatted Go files:\n" + changed.rstrip())


def use_workspace(tree):
    work = tree / "go.work"
    # A clean dn verify runs in a Git archive without ignored files or gitlinks.
    if not work.exists() and not (ROOT / ".git").exists():
        source = Path(os.environ.get("GOWORK", Path(os.environ.get("PWD", ROOT)) / "go.work"))
        if source.is_absolute() and source.name == "go.work" and source.is_file():
            shutil.copy2(source, work)
            for name in MODULES:
                src = source.parent / "deps" / name
                shutil.copytree(src, tree / "deps" / name, dirs_exist_ok=True,
                                ignore=shutil.ignore_patterns(".git", "bin", "*.log"))
    if not work.is_file():
        raise SystemExit("Missing go.work. Use the service checkout with its existing workspace.")
    os.environ["GOWORK"] = str(work)
    modules = json.loads(subprocess.check_output(["go", "work", "edit", "-json"]))
    paths = {Path(entry["DiskPath"]) for entry in modules.get("Use") or []}
    for path in [Path("."), *(Path("deps") / name for name in MODULES)]:
        if path not in paths or not (path / "go.mod").is_file():
            raise SystemExit(f"Missing workspace module: {path}. Check go.work and submodules.")


def check(mode):
    os.chdir(ROOT)
    os.environ.update(GOTOOLCHAIN="local", MISE_AUTO_INSTALL="false")
    if os.environ.get("GITHUB_ACTIONS") != "true":
        os.environ.update(GOPROXY="off", GONOPROXY="none")
    if not Path("go.mod").is_file():
        raise SystemExit("Missing go.mod")
    version = subprocess.check_output(["go", "env", "GOVERSION"], text=True).strip()
    if version != GO:
        raise SystemExit(f"Expected {GO}, found {version}")
    if mode == "full":
        lint = tool("golangci-lint", "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0")
    if mode == "vuln":
        scan = tool("govulncheck", "golang.org/x/vuln/cmd/govulncheck@v1.9.0")
    else:
        check_format()
    if mode == "format":
        return

    # Preserve the working tree even when Go updates sums or tests regenerate fixtures.
    with tempfile.TemporaryDirectory() as tmp:
        tree = Path(tmp).resolve() / "src"
        shutil.copytree(ROOT, tree, symlinks=True, ignore=shutil.ignore_patterns(
            ".git", ".worktrees", ".specstory", "bin", "artifacts", ".env*", "*.log"))
        os.chdir(tree)
        os.environ.pop("ROMA_ROOT", None)
        use_workspace(tree)
        # Test the committed go.mod replacements without local workspace overrides or sums.
        os.environ["GOWORK"] = "off"
        if mode == "vuln":
            run(*scan, "./...")
            return
        if mode == "full":
            # Check the selected production and test dependencies, including local replacements.
            graph = subprocess.check_output(
                ["go", "list", "-deps", "-test", "-f", "{{if .Module}}{{.Module.Path}}{{end}}", "./..."],
                text=True,
            )
            legacy = sorted({m for m in graph.splitlines()
                             if m.startswith("github.com/go-kratos/") and not m.endswith("/v3")})
            if legacy:
                raise SystemExit("Unexpected Kratos modules: " + ", ".join(legacy))
        run("go", "vet", "./...")
        if mode == "full":
            run(*lint, "run", "--allow-parallel-runners", "./...")
            run("go", "test", "-race", "-count=1", "./...")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=["format", "quick", "full", "vuln"], nargs="?", default="full")
    try:
        check(parser.parse_args().mode)
    except subprocess.CalledProcessError as error:
        raise SystemExit(f"{error.cmd[0]} failed (exit {error.returncode})") from error
    except OSError as error:
        raise SystemExit(f"Check failed: {error}") from error
