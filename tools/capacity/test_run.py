import subprocess
import sys
import tempfile
import unittest
from contextlib import nullcontext
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

import run


class RunnerTest(unittest.TestCase):
    def test_ordered_observer_only_on_real_janus(self):
        env = {"CAPACITY_ORDERED": "1", **{"D2_" + k: "local" for k in
               ("LAB_ID", "MONGO_URI", "REDIS_ADDR", "REDIS_PASSWORD", "ETCD_ENDPOINT")}}
        args = SimpleNamespace(clients=32, hz=25, seconds=12, window=5, burst=False)
        for profile, ordered in [(None, False), ("hot", False), ("hot", True), ("spread", True)]:
            with self.subTest(profile=profile, ordered=ordered), patch("run.os", environ=env), \
                    patch("run.sp.check_output", return_value=b'{"passed":true}') as pressure, \
                    patch("run.service", side_effect=[nullcontext(), InterruptedError]) as service:
                with self.assertRaises(InterruptedError):
                    run.exercise(Path("unused"), args, profile, ordered=ordered)
                roma, janus = service.call_args_list
                self.assertNotIn("CAPACITY_ORDERED", pressure.call_args.kwargs["env"])
                self.assertNotIn("CAPACITY_ORDERED", roma.args[1])
                self.assertNotIn("D2_MONGO_URI", janus.args[1])
                self.assertEqual(janus.args[1].get("CAPACITY_ORDERED"), "1" if ordered else None)

    def test_missing_tick_despite_extra_shutdown_samples(self):
        rows = [dict(elapsed_ns=n, goroutines=4, final=False)
                for n in [2000, 1_019_000_000, 2_010_000_000, 3_002_000_000]]
        rows.append(dict(elapsed_ns=3_400_000_000, goroutines=4, final=True))
        run.check_runtime(rows, 2)
        for i in range(len(rows)):
            with self.subTest(index=i), self.assertRaises(RuntimeError):
                run.check_runtime(rows[:i] + rows[i+1:], 2)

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
