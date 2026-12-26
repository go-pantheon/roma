"""One set of isolation checks for D2 workspace drills."""

import json
import os
from pathlib import Path
import re
import runpy
import subprocess as sp


ROOT = Path(os.environ.get("PANTHEON_ROOT", Path(__file__).resolve().parents[3])).resolve()


def check(ok, message):
    if not ok:
        raise RuntimeError(message)


def endpoints(env):
    token = env.get("D2_LAB_ID", "")
    check(re.fullmatch("[a-f0-9]{32}", token), "private D2 lab ID required")
    uri = env.get("D2_MONGO_URI", "")
    suffix = f"/?replicaSet=d2_{token}&w=majority&readConcernLevel=majority&readPreference=primary"
    check(uri.startswith("mongodb://") and uri.endswith(suffix), "wrong Mongo lab")
    addrs = uri[10:-len(suffix)].split(",") + [env.get("D2_ETCD_ENDPOINT", ""), env.get("D2_REDIS_ADDR", "")]
    check(len(addrs) == len(set(addrs)) == 5, "expected five distinct listeners")
    for addr in addrs:
        check(re.fullmatch(r"127\.0\.0\.1:[1-9][0-9]{3,4}", addr)
              and 32768 <= int(addr.split(":")[1]) <= 65535, "expected ephemeral loopback address")
    check(re.fullmatch("[a-f0-9]{48}", env.get("D2_REDIS_PASSWORD", "")), "missing lab Redis authentication")
    return token, addrs


def listeners(pid):
    result = sp.check_output(["lsof", "-nP", "-a", "-p", str(pid), "-iTCP", "-sTCP:LISTEN", "-Fn"],
                             text=True, timeout=5)
    return {line[1:] for line in result.splitlines() if line.startswith("n")}


def verify_lab():
    """Require the current process to be the direct child of the matching lab."""
    token, addrs = endpoints(os.environ)
    lab = runpy.run_path(str(ROOT / "verification/ownership/lab/run.py"))
    path = lab["directory"](token)
    check(not path.is_symlink() and (path / "owner").read_text() == token, "lab owner mismatch")
    try:
        with lab["lock"](path):
            raise RuntimeError("lab inactive")
    except BlockingIOError:
        pass
    check(listeners(os.getppid()) == set(addrs[:4]), "wrong lab relay listeners")
    pid = int((path / "redis-server.pid").read_text())
    check(pid > 1 and listeners(pid) == {addrs[4]}, "wrong Redis listener")
    cmd = sp.check_output(["ps", "-ww", "-p", str(pid), "-o", "ppid=", "-o", "command="],
                          text=True, timeout=5).split()
    check(int(cmd.pop(0)) == os.getppid(), "wrong lab redis parent")
    check(Path(cmd[0]).name == "redis-server" and str(path / "redis-server") in cmd, "wrong Redis directory")
    lab["check_local"]()
    for i, role in enumerate(("m0", "m1", "m2", "etcd")):
        data = json.loads(lab["docker"]("inspect", "--format", "{{json .Config}}", f"d2-{token}-{role}"))
        args = data["Cmd"]
        check(data["Labels"].get(lab["LABEL"]) == token, "lab container label mismatch")
        if role == "etcd":
            check(f"--initial-cluster-token={token}" in args and f"--listen-client-urls=http://{addrs[i]}" in args,
                  "wrong etcd instance")
        else:
            check(args[args.index("--replSet")+1] == "d2_" + token
                  and args[args.index("--port")+1] == addrs[i].split(":")[1], "wrong mongod instance")
    return token
