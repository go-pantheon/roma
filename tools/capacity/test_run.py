import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

import run


class RunnerTest(unittest.TestCase):
    def test_alignment(self):
        events = [dict(ID=1, Sent=1, End=3_000_000, Outcome="ok"),
                  dict(ID=2, Sent=2_000_001, End=5_000_000, Outcome="ok")]
        self.assertEqual(run.timing(events, 2, True), dict(client_peak=2, batches=1, aligned_batches=1))
        events[1]["Sent"] += 1
        self.assertEqual(run.timing(events, 2, True)["aligned_batches"], 0)
        events[1]["Sent"] = events[0]["End"]
        self.assertEqual(run.timing(events, 2, True)["client_peak"], 1)
        events[1].update(Outcome="missed_late", Sent=0)
        self.assertEqual(run.timing(events, 2, True)["aligned_batches"], 0)

    def test_interrupted_child(self):
        with tempfile.TemporaryDirectory() as d:
            tmp = Path(d)
            with self.assertRaises(InterruptedError):
                with run.child([sys.executable, "-c", "import time; time.sleep(60)"],
                               tmp, {}, tmp / "out") as p:
                    raise InterruptedError()
            self.assertIsNotNone(p.returncode)
            self.assertNotEqual(p.returncode, 0)

    def test_early_exit(self):
        with subprocess.Popen([sys.executable, "-c", "pass"]) as p:
            p.wait(timeout=5)
            with self.assertRaisesRegex(RuntimeError, "exited"):
                run.collect({"load": p}, 1)
