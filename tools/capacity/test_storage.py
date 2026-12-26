import unittest

import storage


def window(phase, ok, rejected=0, missed=0):
    return dict(Group="tcp/detail/" + phase, Planned=ok + rejected + missed, OK=ok,
                Rejected=rejected, Start=0, MissedBusy=missed, MissedLate=0, Errors=0, Timeout=0, Passed=not rejected)


class StorageTest(unittest.TestCase):
    def check_windows(self, main, transition, case="peak"):
        rows = [main, transition, window("cold", 25), window("recovery", 80)]
        plan = [dict(Group=r["Group"], Due=0) for r in rows for _ in range(r["Planned"])]
        storage.check_windows(rows, case, plan, 5)

    def test_incomplete_workload(self):
        with self.assertRaisesRegex(RuntimeError, "incomplete phases"):
            storage.check_windows([window("hot", 99, 1)], "peak", [], 5)
        with self.assertRaisesRegex(RuntimeError, "no main successes"):
            self.check_windows(window("hot", 0, 100), window("transition", 48))
        with self.assertRaisesRegex(RuntimeError, "unexpected window"):
            self.check_windows(window("hot", 99, 1), window("transition", 0))
        with self.assertRaisesRegex(RuntimeError, "missing report"):
            storage.check_windows([window("spread", 1)], "g32", [
                dict(Group="tcp/detail/spread", Due=0), dict(Group="ws/detail/spread", Due=0)], 5)

    def test_transition(self):
        hot = window("hot", 99, 1)
        self.check_windows(hot, window("transition", 0, 48))
        self.check_windows(hot, window("transition", 48))
        for case in ("peak", "above"):
            with self.subTest(case=case), self.assertRaisesRegex(RuntimeError, "transition"):
                self.check_windows(hot, window("transition", 0, 47, 1), case)
        with self.assertRaisesRegex(RuntimeError, "transition"):
            self.check_windows(window("hot", 100), window("transition", 47, 0, 1), "below")

    def test_transition_only_rejection_is_not_a_boundary(self):
        with self.assertRaisesRegex(RuntimeError, "main load"):
            self.check_windows(window("hot", 100), window("transition", 47, 1))
