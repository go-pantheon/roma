"""Git hook entrypoints and the matching CI checks. Run from the repository root."""
import json
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
import tempfile


def run(*command, **kwargs):
    subprocess.run(command, check=True, **kwargs)


def output(*command):
    return subprocess.check_output(command, text=True).strip()


def install():
    # Configured hooks coexist with the two hooks installed by dn init.
    if subprocess.run(["git", "hook", "list", "pre-commit"], capture_output=True).returncode not in (0, 1):
        sys.exit("Use Git 2.56 or newer with configured hook support.")
    tools = ["python3", "dn", "bun", "gitleaks", "cz"]
    if Path("go.mod").exists():
        tools.extend(["go", "gofmt", "go-licenses"])
    elif any(Path(".").rglob("*.proto")):
        tools.append("protoc")
    missing = [tool for tool in tools if not shutil.which(tool)]
    if missing:
        sys.exit("Missing tools: " + ", ".join(missing))
    hooks = json.loads(output("dn", "audit"))["hooks"]
    if hooks["customHooksPath"] or "unmanaged" in (hooks["preCommit"], hooks["prePush"]):
        sys.exit("Resolve existing hook ownership before installing. See docs/conventions.md")
    result = json.loads(output("dn", "init"))
    if not result["ok"] or result["skippedHooks"]:
        sys.exit("Could not install DevNorm hooks")
    for event, cmd in [("pre-commit", "python3 -B tools/quality.py staged"),
                       ("commit-msg", "cz check --commit-msg-file")]:
        key = "hook.pantheon-" + event
        # Record the tools selected during setup so IDE commits use the same binaries.
        paths = dict.fromkeys(str(Path(shutil.which(t)).parent) for t in tools)
        prefix = "PATH=" + shlex.quote(os.pathsep.join(paths)) + ':"$PATH" '
        run("git", "config", "--local", "--replace-all", key + ".command", prefix + cmd)
        run("git", "config", "--local", "--replace-all", key + ".event", event)
        run("git", "hook", "list", event)


def licenses(root):
    if (root / "go.mod").is_file():
        run("go-licenses", "check", "--allowed_licenses=MIT,Apache-2.0,BSD-2-Clause,BSD-3-Clause,ISC,MPL-2.0",
            "./...", cwd=root, env=dict(os.environ, GOWORK="off", GOFLAGS="-mod=readonly -buildvcs=false"))


def check_endings(*revisions):
    # Inspect the index or the committed blobs even if the working tree differs.
    raw = subprocess.check_output(["git", "diff", "--raw", "--no-abbrev", "-z",
                                   "--no-renames", "--diff-filter=AMT", *revisions, "--"])
    fields = raw.split(b"\0")
    for metadata, path in zip(fields[::2], fields[1::2]):
        _, mode, _, oid, _ = metadata.split()
        if not mode.startswith(b"100"):
            continue
        blob = subprocess.check_output(["git", "cat-file", "blob", oid])
        if not blob or b"\0" in blob[:8192]:
            continue
        if not blob.endswith(b"\n") or blob[:-1].removesuffix(b"\r").endswith(b"\n"):
            sys.exit(f"Expected one final newline in {os.fsdecode(path)!r}")


def staged():
    run("git", "diff", "--cached", "--check")
    check_endings("--cached")
    run("gitleaks", "git", "--staged", "--redact=100", "--no-banner", ".")
    changed = output("git", "diff", "--cached", "--name-only", "--", "go.mod", "go.sum", "deps")
    if not changed:
        return
    # Only scan indexed project sources. Local replaces must resolve outside the archive.
    with tempfile.TemporaryDirectory() as tmp:
        tree = Path(tmp) / "src"
        tree.mkdir()
        run("git", "checkout-index", "--all", "--prefix=" + str(tree) + os.sep)
        for name in ("fabrica-kit", "fabrica-net", "fabrica-util"):
            sibling = Path.cwd().parent / name
            if sibling.is_dir():
                (tree.parent / name).symlink_to(sibling, target_is_directory=True)
            dep = Path("deps") / name
            if output("git", "ls-files", "--stage", "--", str(dep)).startswith("160000 "):
                if output("git", "diff", "--ignore-submodules=none", "--name-only", "--", str(dep)):
                    sys.exit(f"Check out the staged version of {dep} first")
                dest = tree / dep
                dest.parent.mkdir(exist_ok=True)
                if dest.is_dir():
                    dest.rmdir()
                dest.symlink_to(dep.resolve(), target_is_directory=True)
        licenses(tree)


def ci(base):
    sha = output("git", "rev-parse", "--verify", "--end-of-options", base + "^{commit}")
    # A rewind has no new commits. Only a root commit lacks a parent to compare.
    if sha == output("git", "rev-parse", "HEAD"):
        if " " in output("git", "rev-list", "--parents", "-1", "HEAD"):
            licenses(Path.cwd())
            return
        commits = "HEAD"
    else:
        commits = sha + "..HEAD"
    run("git", "diff", "--check", sha, "HEAD")
    check_endings(sha, "HEAD")
    run("gitleaks", "git", "--redact=100", "--no-banner", "--log-opts=" + commits, ".")
    run("cz", "check", "--rev-range", commits)
    licenses(Path.cwd())


if __name__ == "__main__":
    os.chdir(Path(__file__).resolve().parents[1])
    try:
        if sys.argv[1:] == ["install"]:
            install()
        elif sys.argv[1:] == ["staged"]:
            staged()
        elif sys.argv[1:] == ["licenses"]:
            licenses(Path.cwd())
        elif len(sys.argv) == 3 and sys.argv[1] == "ci":
            ci(sys.argv[2])
        else:
            sys.exit("usage: tools/quality.py install | staged | licenses | ci BASE")
    except subprocess.CalledProcessError as exc:
        sys.exit(exc.returncode)
