import contextlib
import io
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

    def test_case_names_are_mode_specific(self):
        base = ["--out", "unused"]
        ordered = ["smoke", "read272", "read276", "read800", "readLong", "g128"]
        self.assertEqual(storage.parse_args(base + ["--ordered"] + ordered).cases, ordered)
        self.assertEqual(storage.parse_args(base + list(storage.CASES)).cases, list(storage.CASES))
        self.assertEqual(storage.ORDERED_CASES, dict(
            smoke=storage.CASES["smoke"], read272=storage.CASES["below"], read276=storage.CASES["above"],
            read800=storage.CASES["peak"], readLong=("hot", 32, 25, 35), g128=storage.CASES["g128"]))
        for mode, invalid in [(["--ordered"], ["light", "g32", "g64", "below", "above", "peak"]),
                              ([], ["read272", "read276", "read800", "readLong"])]:
            for name in invalid:
                with self.subTest(name=name), contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as e:
                    storage.parse_args(base + mode + ["smoke", name])
                self.assertEqual(e.exception.code, 2)

    def test_ordered_steady_windows(self):
        for case in ("read272", "read276", "read800", "readLong"):
            with self.subTest(case=case):
                self.check_windows(window("hot", 95, missed=5), window("transition", 48), case)
                for bad in (window("hot", 94, missed=6), window("hot", 99, 1),
                            dict(window("hot", 100), Errors=1), dict(window("hot", 100), Passed=False)):
                    with self.assertRaises(RuntimeError):
                        self.check_windows(bad, window("transition", 48), case)
                with self.assertRaisesRegex(RuntimeError, "transition"):
                    self.check_windows(window("hot", 100), window("transition", 47, 1), case)

    def test_ordered_gateway_includes_warmup(self):
        row = window("spread", 160)
        counts = dict(visitors=16, rooms=16, exhausted=0, details=176, rejected=0,
                      by_uid_ok=[11] * 16, by_uid_rejected=[0] * 16)
        data = dict(profile="spread", clients=16, window=5, reports=[row], events=[{}] * 160,
                    plan=[dict(Group=row["Group"], Due=0)] * 160, passed=True, load_exit=0, samples=[],
                    storage=dict(drained=True, rooms=16, released=16, leases=0), counts=counts)
        self.assertEqual(storage.validate(data, "smoke"), (160, 0))
        with self.assertRaisesRegex(RuntimeError, "by_uid_ordered"):
            storage.validate(data, "smoke", ordered=True)
        valid = dict(counts, by_uid_ordered=[11] * 16)
        self.assertEqual(storage.validate(dict(data, counts=valid), "smoke", ordered=True), (160, 0))
        for bad in ([11] * 15, [10, 12] + [11] * 14, [10] * 16, [11.0] * 16, [True] * 16, "11"):
            with self.subTest(tails=bad), self.assertRaises(RuntimeError):
                storage.validate(dict(data, counts=dict(valid, by_uid_ordered=bad)), "smoke", ordered=True)
        for bad in (dict(by_uid_ok=[11.0] * 16), dict(by_uid_rejected=[1] + [0] * 15),
                    dict(by_uid_ordered=[10] * 16, by_uid_ok=[10] * 16),
                    dict(by_uid_ordered=[0, 22] + [11] * 14, by_uid_ok=[0, 22] + [11] * 14)):
            with self.subTest(counts=bad), self.assertRaises(RuntimeError):
                storage.validate(dict(data, counts=valid | bad), "smoke", ordered=True)
