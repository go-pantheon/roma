"""Exercise cancellation with disposable children and no network services."""
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import time
import unittest


HERE = Path(__file__).resolve().parent

# Pause the real CLI at the first copy so cancellation does not depend on
# source size. All files live under the enclosing test's private TMPDIR.
COPY = """
import pathlib, runpy, shutil, sys, time
def pause(src, dst, *args, **kwargs):
    pathlib.Path("ready").touch()
    for i in range(500):
        if pathlib.Path("resume").exists():
            return
        time.sleep(.01)
    raise TimeoutError("parent did not resume the copy")
shutil.copytree = pause
sys.argv = [sys.argv[1], '--check']
runpy.run_path(sys.argv[0], run_name='__main__')
"""

# As in a Go build, the direct child creates another process. The ready
# marker proves the grandchild is running before we cancel the parent.
BUILD = """
import pathlib, signal, sys, tempfile
sys.path.insert(0, str(pathlib.Path(sys.argv[1]).parent))
import run
for sig in (signal.SIGTERM, signal.SIGHUP):
    signal.signal(sig, run.cancel)
worker = "import pathlib,time; pathlib.Path('ready').touch(); time.sleep(15)"
builder = "import subprocess,sys;subprocess.run([sys.executable, '-c', sys.argv[1]], check=True)"
with tempfile.TemporaryDirectory(prefix='d2-canary-'):
    run.run_child([sys.executable, '-c', builder, worker], timeout=10)
"""


class Interrupt(unittest.TestCase):
    def test_cancel_go_build(self):
        # Exercise the real toolchain. An interrupted Go command can leave
        # its work tree outside the runner's TemporaryDirectory.
        for tool in ("canary", "ingress", "soak"):
            option = "--check" if tool == "canary" else "--self-test"
            for sig in (signal.SIGTERM, signal.SIGHUP):
                with self.subTest(tool=tool, sig=sig), tempfile.TemporaryDirectory() as directory:
                    root = Path(directory)
                    neighbor = root / "keep"
                    neighbor.touch()
                    env = dict(os.environ, TMPDIR=directory, GOTMPDIR=directory)
                    cmd = [sys.executable, "-B", HERE.parent / tool / "run.py", option]
                    with subprocess.Popen(cmd, cwd=root, env=env, stdout=subprocess.DEVNULL) as child:
                        deadline = time.monotonic() + 30
                        try:
                            while not (any(root.glob("go-build*")) or any(root.glob("d2-*/go-build*"))):
                                self.assertIsNone(child.poll())
                                self.assertLess(time.monotonic(), deadline)
                                time.sleep(.005)
                            child.send_signal(sig)
                            self.assertEqual(child.wait(timeout=15), 128 + sig)
                        finally:
                            if child.poll() is None:
                                child.terminate()
                    self.assertEqual(list(root.iterdir()), [neighbor])

    def cancel(self, probe, sig):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            env = dict(os.environ, TMPDIR=directory)
            # An inherited pipe reaches EOF only when every descendant exits.
            with subprocess.Popen([sys.executable, "-B", "-c", probe, HERE / "run.py"],
                                  env=env, cwd=root, stdout=subprocess.PIPE) as child:
                try:
                    deadline = time.monotonic() + 15
                    while not (root / "ready").exists():
                        self.assertIsNone(child.poll())
                        self.assertLess(time.monotonic(), deadline)
                        time.sleep(0.01)
                    self.assertTrue(list(root.glob("d2-canary-*")))
                    child.send_signal(sig)
                    (root / "resume").touch()
                    child.communicate(timeout=8)
                    self.assertEqual(list(root.glob("d2-canary-*")), [])
                    self.assertEqual(child.returncode, 128 + sig)
                finally:
                    if child.poll() is None:
                        child.kill()

    def test_cancel_copy(self):
        for sig in (signal.SIGTERM, signal.SIGHUP):
            with self.subTest(sig=sig):
                self.cancel(COPY, sig)

    def test_cancel_child_and_grandchild(self):
        for sig in (signal.SIGTERM, signal.SIGHUP):
            with self.subTest(sig=sig):
                self.cancel(BUILD, sig)


if __name__ == "__main__":
    unittest.main()
