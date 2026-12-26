import os
import subprocess
import sys
import unittest
from unittest.mock import patch

import resources


CHILD = """
import sys, time
while time.process_time() < 0.1:
    pass
print(time.process_time(), flush=True)
sys.stdin.readline()
files = [open('/dev/null') for _ in range(80)]
print('open', flush=True)
sys.stdin.readline()
for file in files:
    file.close()
print('closed', flush=True)
sys.stdin.readline()
"""


class ResourcesTest(unittest.TestCase):
    def test_child(self):
        with subprocess.Popen(
            [sys.executable, "-B", "-c", CHILD, "private-argument"],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True,
        ) as child:
            try:
                cpu = float(child.stdout.readline())
                first = resources.sample(child.pid)
                self.assertEqual(set(first), {
                    "pid", "cpu_seconds", "rss_bytes", "fd_count", "threads", "unsupported",
                })
                self.assertEqual(first["pid"], child.pid)
                self.assertAlmostEqual(first["cpu_seconds"], cpu, delta=0.03)
                self.assertGreater(first["rss_bytes"], 0)
                self.assertGreaterEqual(first["threads"], 1)
                self.assertIn("network", first["unsupported"])
                self.assertNotIn("private-argument", repr(first))
                for state, delta in (("open", 80), ("closed", 0)):
                    child.stdin.write("\n")
                    child.stdin.flush()
                    self.assertEqual(child.stdout.readline().strip(), state)
                    current = resources.sample(child.pid)
                    self.assertEqual(current["fd_count"], first["fd_count"] + delta)
                    self.assertGreaterEqual(current["cpu_seconds"], first["cpu_seconds"])
            finally:
                child.stdin.close()
                child.wait(timeout=5)
        self.assertEqual(child.returncode, 0)
        with self.assertRaises(OSError):
            resources.sample(child.pid)

    @unittest.skipUnless(hasattr(os, "waitid"), "requires non-reaping wait")
    def test_exited_child_still_reapable(self):
        with subprocess.Popen([sys.executable, "-B", "-c", "raise SystemExit(7)"]) as child:
            os.waitid(os.P_PID, child.pid, os.WEXITED | os.WNOWAIT)
            with self.assertRaises(OSError):
                resources.sample(child.pid)
            self.assertEqual(child.wait(), 7)

    def test_linux_stat(self):
        stat = (f"42 (a ) b) S {os.getpid()} 1 2 3 4 5 6 7 8 9 "
                "60 90 0 0 20 0 4 0 1234 99999 17 0").encode()
        with patch("resources.Path.read_bytes", return_value=stat), \
             patch("os.listdir", return_value=["0", "3"]), \
             patch("os.sysconf", side_effect={"SC_CLK_TCK": 100, "SC_PAGE_SIZE": 4096}.__getitem__):
            self.assertEqual(resources._linux(42), (1.5, 17 * 4096, 2, 4))

    def test_reject_non_child_and_invalid_pid(self):
        with self.assertRaises(ChildProcessError):
            resources.sample(os.getpid())
        for pid in (0, -1, True, "1", 2**32 + os.getpid()):
            with self.subTest(pid=pid), self.assertRaises(ValueError):
                resources.sample(pid)
