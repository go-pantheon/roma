"""Unit tests for black-box verification helpers in check.py."""
from contextlib import redirect_stderr
import hashlib
import io
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import check

VALID_LINES = (
    'time=2026-12-30T00:50:01.252+08:00 level=INFO msg="Register gamedata admin gRPC service"',
    'time=2026-12-30T00:50:01.252+08:00 level=INFO msg="Register storage admin gRPC service"',
    'time=2026-12-30T00:50:01.253+08:00 level=INFO msg="server request" kind=server component=grpc '
    'operation=/player.admin.gamedata.v1.GamedataAdmin/GetItemList code=200 latency=1.209e-06',
    'time=2026-12-30T00:50:01.254+08:00 level=ERROR msg="server request" kind=server component=grpc '
    'operation=/player.admin.storage.v1.StorageAdmin/AddItem code=501 latency=3.167e-06',
    'time=2026-12-30T00:50:01.254+08:00 level=INFO msg="[gRPC] server stopping"',
)


class VerifyAdminVerboseStderrTests(unittest.TestCase):
    def test_accepts_valid_closed_set_logs(self):
        check.verify_admin_verbose_stderr("\n".join(VALID_LINES) + "\n")

    def test_accepts_utc_and_nanosecond_timestamps(self):
        lines = [
            line.replace("2026-12-30T00:50:01.252+08:00", "2026-12-30T00:50:01Z")
            .replace("2026-12-30T00:50:01.253+08:00", "2026-12-30T00:50:01.123456789-07:00")
            .replace("latency=1.209e-06", "latency=0")
            for line in VALID_LINES
        ]
        check.verify_admin_verbose_stderr("\n".join(lines) + "\n")

    def test_rejects_additional_unknown_log_line_without_echoing_raw_text(self):
        extra = (
            'time=2026-12-30T00:52:18.379+08:00 level=ERROR msg="request rejected" '
            'kind=server component=grpc operation=/player.admin.storage.v1.StorageAdmin/AddItem '
            'uid=17 reason=DEMO-DENIED'
        )
        stderr = "\n".join([*VALID_LINES[:3], extra, *VALID_LINES[3:]]) + "\n"
        with self.assertRaises(RuntimeError) as ctx:
            check.verify_admin_verbose_stderr(stderr)
        msg = str(ctx.exception)
        self.assertIn("line 4", msg)
        for leaked in ("DEMO-DENIED", "uid=17", "request rejected", "AddItem"):
            self.assertNotIn(leaked, msg)

    def test_rejects_r41_extra_attributes_without_echoing_raw_text(self):
        r41_lines = [
            VALID_LINES[0],
            VALID_LINES[1],
            'time=2026-12-30T00:42:03.753+08:00 level=INFO msg="server request" kind=server component=grpc '
            'operation=/player.admin.gamedata.v1.GamedataAdmin/GetItemList args="" code=200 reason="" latency=5.542e-06',
            'time=2026-12-30T00:42:03.753+08:00 level=ERROR msg="server request" kind=server component=grpc '
            'operation=/player.admin.storage.v1.StorageAdmin/AddItem args="id:17  items:{key:1  value:1}" '
            'code=501 reason="" latency=2.8458e-05 error="rpc error: code = Unimplemented desc = '
            'StorageAdmin.AddItem is not implemented" stack="rpc error: code = Unimplemented desc = '
            'StorageAdmin.AddItem is not implemented"',
            VALID_LINES[4],
        ]
        with self.assertRaises(RuntimeError) as ctx:
            check.verify_admin_verbose_stderr("\n".join(r41_lines) + "\n")
        msg = str(ctx.exception)
        self.assertIn("line 3", msg)
        for leaked in ("args=", "id:17", "Unimplemented", "StorageAdmin.AddItem is not implemented"):
            self.assertNotIn(leaked, msg)

    def test_rejects_silent_or_dropped_logs(self):
        cases = (
            ("empty", ""),
            ("whitespace", "   \n"),
            ("only_framework", "\n".join([VALID_LINES[0], VALID_LINES[1], VALID_LINES[4]]) + "\n"),
            ("missing_add_item", "\n".join([VALID_LINES[0], VALID_LINES[1], VALID_LINES[2], VALID_LINES[4]]) + "\n"),
            ("missing_get_item_list", "\n".join([VALID_LINES[0], VALID_LINES[1], VALID_LINES[3], VALID_LINES[4]]) + "\n"),
            ("missing_stop", "\n".join(VALID_LINES[:4]) + "\n"),
            ("duplicate_summary", "\n".join([*VALID_LINES[:3], VALID_LINES[2], *VALID_LINES[3:]]) + "\n"),
            ("swapped_requests", "\n".join([VALID_LINES[0], VALID_LINES[1], VALID_LINES[3], VALID_LINES[2], VALID_LINES[4]]) + "\n"),
        )
        for name, stderr in cases:
            with self.subTest(case=name), self.assertRaises(RuntimeError):
                check.verify_admin_verbose_stderr(stderr)

    def test_rejects_invalid_timestamps(self):
        bad_timestamps = (
            "not-a-timestamp",
            "2026-02-30T00:50:01.252+08:00",
            "2026-13-01T00:50:01.252+08:00",
            "2026-12-30T24:00:00+08:00",
            "2026-12-30T00:50:01+25:00",
            "2026-12-30T00:50:01+08:60",
            "2026-12-30T00:50:01",
            "0000-01-01T00:00:00Z",
        )
        for bad_ts in bad_timestamps:
            mutated = [VALID_LINES[0].replace("2026-12-30T00:50:01.252+08:00", bad_ts), *VALID_LINES[1:]]
            with self.subTest(ts=bad_ts):
                with self.assertRaises(RuntimeError) as ctx:
                    check.verify_admin_verbose_stderr("\n".join(mutated) + "\n")
                self.assertNotIn(bad_ts, str(ctx.exception))

    def test_rejects_invalid_latency_fields_and_whitespace(self):
        cases = (
            ("duration_unit", VALID_LINES[2].replace("latency=1.209e-06", "latency=5ms")),
            ("negative_latency", VALID_LINES[2].replace("latency=1.209e-06", "latency=-1e-06")),
            ("overflow_latency", VALID_LINES[2].replace("latency=1.209e-06", "latency=1e999")),
            ("extra_field", VALID_LINES[2] + " uid=17"),
            ("wrong_code", VALID_LINES[3].replace("code=501", "code=500")),
            ("unknown_op", VALID_LINES[2].replace("/player.admin.gamedata.v1.GamedataAdmin/GetItemList", "unknown")),
            ("trailing_space", VALID_LINES[2] + " "),
            ("panic_recovered", VALID_LINES[2].replace('msg="server request"', 'msg="panic recovered"')),
        )
        for name, bad_line in cases:
            idx = 3 if name == "wrong_code" else 2
            mutated = list(VALID_LINES)
            mutated[idx] = bad_line
            with self.subTest(case=name):
                with self.assertRaises(RuntimeError) as ctx:
                    check.verify_admin_verbose_stderr("\n".join(mutated) + "\n")
                self.assertNotIn(bad_line, str(ctx.exception))

    def test_rejects_blank_lines_and_carriage_returns(self):
        with self.assertRaises(RuntimeError):
            check.verify_admin_verbose_stderr("\n".join(VALID_LINES[:2]) + "\n\n" + "\n".join(VALID_LINES[2:]) + "\n")
        with self.assertRaises(RuntimeError):
            check.verify_admin_verbose_stderr("\r\n".join(VALID_LINES) + "\r\n")


class VerifyInvalidPackStderrTests(unittest.TestCase):
    CATALOG = Path("/demo/trial/catalog")
    EMPTY_REASON = "prize is empty"
    OVER_REASON = "pack prize for item 3 exceeds max 100"

    def _load_line(self, reason, catalog=None):
        target = self.CATALOG if catalog is None else catalog
        return f"roma-player: 加载游戏数据 {target} 失败：ResourcePack ID=1: {reason}"

    def test_accepts_exact_direct_and_player_stderr(self):
        for reason in (self.EMPTY_REASON, self.OVER_REASON):
            load_line = self._load_line(reason)
            with self.subTest(reason=reason):
                check.verify_invalid_pack_direct_stderr(load_line + "\n", self.CATALOG, reason)
                check.verify_invalid_pack_player_stderr(
                    f"{load_line}\n演示失败 · 服务未确认玩家登录\n", self.CATALOG, reason
                )

    def test_rejects_room_startup_and_loopback_failures(self):
        load_line = self._load_line(self.EMPTY_REASON)
        cases = (
            ("room_start_stage", f"{load_line}\n演示失败 · 服务未确认房间启动\n"),
            (
                "loopback_and_room_stage",
                f"{load_line}\nroma-room: listen tcp4 127.0.0.1:0: bind: operation not permitted\n"
                "演示失败 · 服务未确认房间启动\n",
            ),
            (
                "swallowed_extra_error",
                f"{load_line}\nroma-room: listen tcp4 127.0.0.1:0: bind: operation not permitted\n"
                "演示失败 · 服务未确认玩家登录\n",
            ),
            ("only_player_stage", "演示失败 · 服务未确认玩家登录\n"),
            ("missing_final_line", f"{load_line}\n"),
            ("reversed_order", f"演示失败 · 服务未确认玩家登录\n{load_line}\n"),
        )
        for name, stderr in cases:
            with self.subTest(case=name), self.assertRaises(RuntimeError):
                check.verify_invalid_pack_player_stderr(stderr, self.CATALOG, self.EMPTY_REASON)

    def test_rejects_scattered_hits_wrong_reason_and_noise(self):
        cases = (
            ("scattered_lines", "other: ResourcePack ID=1\nother: prize is empty\n演示失败 · 服务未确认玩家登录\n"),
            ("wrong_catalog", f"{self._load_line(self.EMPTY_REASON, Path('/other/catalog'))}\n演示失败 · 服务未确认玩家登录\n"),
            ("wrong_reason", f"{self._load_line(self.OVER_REASON)}\n演示失败 · 服务未确认玩家登录\n"),
            ("wrong_id", f"roma-player: 加载游戏数据 {self.CATALOG} 失败：ResourcePack ID=10: {self.EMPTY_REASON}\n演示失败 · 服务未确认玩家登录\n"),
            ("extra_panic_line", f"{self._load_line(self.EMPTY_REASON)}\npanic: boom\n演示失败 · 服务未确认玩家登录\n"),
            ("crlf", f"{self._load_line(self.EMPTY_REASON)}\r\n演示失败 · 服务未确认玩家登录\r\n"),
            ("missing_newline", f"{self._load_line(self.EMPTY_REASON)}\n演示失败 · 服务未确认玩家登录"),
        )
        for name, stderr in cases:
            with self.subTest(case=name), self.assertRaises(RuntimeError):
                check.verify_invalid_pack_player_stderr(stderr, self.CATALOG, self.EMPTY_REASON)

        with self.assertRaises(RuntimeError):
            check.verify_invalid_pack_direct_stderr(
                f"{self._load_line(self.EMPTY_REASON)}\nREADY 127.0.0.1:9000 boot\n",
                self.CATALOG,
                self.EMPTY_REASON,
            )


class VerifyPlayerDeliveryTests(unittest.TestCase):
    def test_accepts_final_dual_delivery_markers(self):
        for stdout in (
            "DELIVERY_DIAG_OK\nDELIVERY_OK\n",
            "login deferred\ntick delivered\nDELIVERY_DIAG_OK\nDELIVERY_OK\n",
        ):
            with self.subTest(stdout=stdout):
                check.verify_player_delivery_output(stdout, "", 0)

    def test_rejects_bad_delivery_output(self):
        cases = (
            ("old_single_marker_only", "DELIVERY_OK\n", "", 0),
            ("old_single_marker_with_prefix", "login deferred\ntick delivered\nDELIVERY_OK\n", "", 0),
            ("old_single_marker_with_trailing", "step 1\nDELIVERY_OK\nsummary\n", "", 0),
            ("only_diag_marker", "DELIVERY_DIAG_OK\n", "", 0),
            ("reversed_markers", "DELIVERY_OK\nDELIVERY_DIAG_OK\n", "", 0),
            ("gap_between_markers", "DELIVERY_DIAG_OK\nmiddle\nDELIVERY_OK\n", "", 0),
            ("trailing_after_dual", "DELIVERY_DIAG_OK\nDELIVERY_OK\nsummary\n", "", 0),
            ("nonzero_exit", "DELIVERY_DIAG_OK\nDELIVERY_OK\n", "", 1),
            ("panic_in_stderr", "DELIVERY_DIAG_OK\nDELIVERY_OK\n", "panic: boom\n", 0),
            ("empty_stdout", "", "", 0),
            ("missing_newline", "DELIVERY_DIAG_OK\nDELIVERY_OK", "", 0),
            ("crlf", "DELIVERY_DIAG_OK\r\nDELIVERY_OK\r\n", "", 0),
            ("crlf_diag_only", "DELIVERY_DIAG_OK\r\nDELIVERY_OK\n", "", 0),
            ("missing_marker", "step 1\nstep 2\n", "", 0),
            ("substring_prefix", "DELIVERY_DIAG_OK\nPRE_DELIVERY_OK\n", "", 0),
            ("substring_suffix", "DELIVERY_DIAG_OK\nDELIVERY_OK_EXTRA\n", "", 0),
            ("diag_substring_suffix", "DELIVERY_DIAG_OK_EXTRA\nDELIVERY_OK\n", "", 0),
            ("duplicate_delivery_ok", "DELIVERY_OK\nDELIVERY_DIAG_OK\nDELIVERY_OK\n", "", 0),
            ("duplicate_diag_ok", "DELIVERY_DIAG_OK\nDELIVERY_DIAG_OK\nDELIVERY_OK\n", "", 0),
            ("secret_not_echoed", "SECRET-PAYLOAD\nDELIVERY_OK\n", "", 0),
        )
        for name, stdout, stderr, code in cases:
            with self.subTest(case=name), self.assertRaises(check.CheckFailure) as ctx:
                check.verify_player_delivery_output(stdout, stderr, code)
            self.assertNotIn("SECRET-PAYLOAD", str(ctx.exception))
            self.assertNotIn("boom", str(ctx.exception))

    def test_verify_player_delivery_invokes_only_flag_with_tick_budget_and_rejects_extra_args(self):
        calls = []

        def fake_invoke(*args, timeout=None):
            calls.append((args, timeout))
            if len(args) == 2 and args[1] == "--delivery":
                return subprocess.CompletedProcess(args, 0, "step\nDELIVERY_DIAG_OK\nDELIVERY_OK\n", "")
            return subprocess.CompletedProcess(args, 1, "", "roma-player: usage\n")

        with tempfile.TemporaryDirectory() as tmp:
            binary = Path(tmp) / "roma-player"
            binary.write_text("#!/bin/sh\n", encoding="utf-8")
            check.verify_player_delivery(binary, fake_invoke)

        self.assertEqual(len(calls), 3)
        self.assertEqual(calls[0][0], (binary, "--delivery"))
        self.assertGreaterEqual(calls[0][1], 120)
        self.assertEqual(calls[1][0], (binary, "--delivery", "--unexpected"))
        self.assertEqual(calls[2][0], (binary, "--delivery", "extra"))

    def test_verify_player_delivery_rejects_missing_binary_and_accepted_extra_args(self):
        with tempfile.TemporaryDirectory() as tmp:
            missing = Path(tmp) / "roma-player"
            with self.assertRaises(check.CheckFailure):
                check.verify_player_delivery(missing, lambda *a, **kw: None)

            binary = Path(tmp) / "roma-player"
            binary.write_text("#!/bin/sh\n", encoding="utf-8")
            bad_extra_results = (
                ("exit_zero", subprocess.CompletedProcess((), 0, "", "usage\n")),
                ("stdout_present", subprocess.CompletedProcess((), 1, "DELIVERY_OK\n", "usage\n")),
                ("diag_stdout_present", subprocess.CompletedProcess((), 1, "DELIVERY_DIAG_OK\n", "usage\n")),
                ("empty_stderr", subprocess.CompletedProcess((), 1, "", "")),
                ("panic_stderr", subprocess.CompletedProcess((), 1, "", "panic: bad\n")),
            )
            for name, bad_res in bad_extra_results:
                def fake_invoke(*args, timeout=None, res=bad_res):
                    if len(args) == 2:
                        return subprocess.CompletedProcess(args, 0, "DELIVERY_DIAG_OK\nDELIVERY_OK\n", "")
                    return res

                with self.subTest(case=name), self.assertRaises(check.CheckFailure):
                    check.verify_player_delivery(binary, fake_invoke)


class VerifyGateDownlinkTests(unittest.TestCase):
    def test_accepts_final_standalone_downlink_ok(self):
        for stdout, stderr in (
            ("DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", ""),
            (
                "dual gateway delivered\npartial verified\nDOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n",
                "stop by trigger\nTcpListener use of closed network connection\n",
            ),
            ("step 1\nDOWNLINK_SLOW_OK\nstep 3\nDOWNLINK_TRANSPORT_OK\nfinal\nDOWNLINK_OK\n", ""),
        ):
            with self.subTest(stdout=stdout, stderr=stderr):
                check.verify_gate_downlink_output(stdout, stderr, 0)

    def test_rejects_bad_downlink_output(self):
        cases = (
            ("nonzero_exit", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "", 1),
            ("panic_in_stderr", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "panic: boom\n", 0),
            ("stderr_contains_downlink_ok", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "info DOWNLINK_OK\n", 0),
            ("stderr_contains_downlink_slow_ok", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "DOWNLINK_SLOW_OK\n", 0),
            ("stderr_contains_downlink_transport_ok", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "warn DOWNLINK_TRANSPORT_OK\n", 0),
            ("stderr_contains_downlink_discovery_ok", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "DOWNLINK_DISCOVERY_OK\n", 0),
            ("stderr_contains_discovery_sent", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "DISCOVERY_SENT\n", 0),
            ("stdout_contains_downlink_discovery_ok", "DOWNLINK_DISCOVERY_OK\nDOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "", 0),
            ("empty_stdout", "", "", 0),
            ("missing_newline", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK", "", 0),
            ("crlf", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\r\n", "", 0),
            ("slow_crlf", "DOWNLINK_SLOW_OK\r\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "", 0),
            ("transport_crlf", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\r\nDOWNLINK_OK\n", "", 0),
            ("missing_markers", "step 1\nstep 2\n", "", 0),
            ("missing_slow_marker", "DOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "", 0),
            ("missing_transport_marker_r71_only", "DOWNLINK_SLOW_OK\nDOWNLINK_OK\n", "", 0),
            ("missing_ok_marker", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\n", "", 0),
            ("not_final_line", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\nextra\n", "", 0),
            ("slow_after_ok", "DOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\nDOWNLINK_SLOW_OK\n", "", 0),
            ("transport_before_slow", "DOWNLINK_TRANSPORT_OK\nDOWNLINK_SLOW_OK\nDOWNLINK_OK\n", "", 0),
            ("transport_after_ok", "DOWNLINK_SLOW_OK\nDOWNLINK_OK\nDOWNLINK_TRANSPORT_OK\n", "", 0),
            ("slow_and_transport_same_line", "DOWNLINK_SLOW_OK DOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "", 0),
            ("substring_prefix", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nPRE_DOWNLINK_OK\n", "", 0),
            ("substring_suffix", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK_EXTRA\n", "", 0),
            ("ok_space_suffix", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK extra\n", "", 0),
            ("ok_standalone_plus_suffixed", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK extra\nDOWNLINK_OK\n", "", 0),
            ("duplicate_marker", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\nDOWNLINK_OK\n", "", 0),
            ("slow_substring_prefix", "PRE_DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "", 0),
            ("slow_substring_suffix", "DOWNLINK_SLOW_OK_EXTRA\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "", 0),
            ("slow_space_suffix", "DOWNLINK_SLOW_OK extra\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "", 0),
            ("slow_vt_suffix", "DOWNLINK_SLOW_OK\x0bEXTRA\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "", 0),
            ("slow_ls_suffix", "DOWNLINK_SLOW_OK\u2028EXTRA\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "", 0),
            ("slow_duplicate_marker", "DOWNLINK_SLOW_OK\nDOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "", 0),
            ("slow_standalone_plus_suffixed", "DOWNLINK_SLOW_OK\nDOWNLINK_SLOW_OK extra\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "", 0),
            ("transport_substring_prefix", "DOWNLINK_SLOW_OK\nPRE_DOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "", 0),
            ("transport_substring_suffix", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK_EXTRA\nDOWNLINK_OK\n", "", 0),
            ("transport_space_suffix", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK extra\nDOWNLINK_OK\n", "", 0),
            ("transport_leading_space", "DOWNLINK_SLOW_OK\n DOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "", 0),
            ("transport_vt_suffix", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\x0bEXTRA\nDOWNLINK_OK\n", "", 0),
            ("transport_ls_suffix", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\u2028EXTRA\nDOWNLINK_OK\n", "", 0),
            ("transport_duplicate_marker", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "", 0),
            ("transport_standalone_plus_suffixed", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_TRANSPORT_OK extra\nDOWNLINK_OK\n", "", 0),
        )
        for name, stdout, stderr, code in cases:
            with self.subTest(case=name), self.assertRaises(RuntimeError):
                check.verify_gate_downlink_output(stdout, stderr, code)

    def test_verify_gate_downlink_invokes_expected_commands_and_rejects_bad_args(self):
        calls = []

        def fake_invoke(*args, timeout=None):
            calls.append((args, timeout))
            if len(args) == 2 and args[1] == "--downlink" and args[0].name == "janus-room":
                return subprocess.CompletedProcess(
                    args, 0, "step\nDOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", ""
                )
            return subprocess.CompletedProcess(args, 1, "", "usage error\n")

        with tempfile.TemporaryDirectory() as tmp:
            janus = Path(tmp) / "janus-room"
            broadcaster = Path(tmp) / "roma-broadcast"
            janus.write_text("#!/bin/sh\n", encoding="utf-8")
            broadcaster.write_text("#!/bin/sh\n", encoding="utf-8")
            check.verify_gate_downlink(janus, broadcaster, fake_invoke)

        self.assertEqual(len(calls), 13)
        self.assertEqual(calls[0][0], (janus, "--downlink"))
        self.assertGreaterEqual(calls[0][1], 120)
        self.assertEqual(
            [c[0] for c in calls[1:4]],
            [
                (janus, "--downlink", "--unexpected"),
                (janus, "--downlink", "extra"),
                (janus, "--downlink", "--room", "72"),
            ],
        )
        self.assertEqual(
            [c[0] for c in calls[4:]],
            [
                (broadcaster, "--downlink"),
                (broadcaster, "--downlink", "127.0.0.1:1", "extra"),
                (broadcaster, "--downlink", "192.0.2.1:9100"),
                (broadcaster, "--downlink-partial"),
                (broadcaster, "--downlink-partial", "127.0.0.1:1", "extra"),
                (broadcaster, "--downlink-partial", "192.0.2.1:9100"),
                (broadcaster, "--downlink-slow"),
                (broadcaster, "--downlink-slow", "127.0.0.1:1", "extra"),
                (broadcaster, "--downlink-slow", "192.0.2.1:9100"),
            ],
        )

    def test_verify_gate_downlink_rejects_missing_binaries_and_accepted_bad_args(self):
        with tempfile.TemporaryDirectory() as tmp:
            janus = Path(tmp) / "janus-room"
            broadcaster = Path(tmp) / "roma-broadcast"
            with self.assertRaises(RuntimeError):
                check.verify_gate_downlink(janus, broadcaster, lambda *a, **kw: None)

            janus.write_text("#!/bin/sh\n", encoding="utf-8")
            with self.assertRaises(RuntimeError):
                check.verify_gate_downlink(janus, broadcaster, lambda *a, **kw: None)

            broadcaster.write_text("#!/bin/sh\n", encoding="utf-8")
            bad_cases = (
                ("janus_extra_exit_zero", "janus-room", subprocess.CompletedProcess((), 0, "", "usage\n")),
                ("janus_extra_stdout", "janus-room", subprocess.CompletedProcess((), 1, "DOWNLINK_OK\n", "usage\n")),
                ("janus_extra_slow_stdout", "janus-room", subprocess.CompletedProcess((), 1, "DOWNLINK_SLOW_OK\n", "usage\n")),
                ("janus_extra_transport_stdout", "janus-room", subprocess.CompletedProcess((), 1, "DOWNLINK_TRANSPORT_OK\n", "usage\n")),
                ("janus_extra_transport_stderr", "janus-room", subprocess.CompletedProcess((), 1, "", "DOWNLINK_TRANSPORT_OK\n")),
                ("janus_extra_empty_stderr", "janus-room", subprocess.CompletedProcess((), 1, "", "")),
                ("janus_extra_panic", "janus-room", subprocess.CompletedProcess((), 1, "", "panic: bad\n")),
                ("broadcast_exit_zero", "roma-broadcast", subprocess.CompletedProcess((), 0, "", "usage\n")),
                ("broadcast_stdout_sent", "roma-broadcast", subprocess.CompletedProcess((), 1, "DOWNLINK_SENT\n", "usage\n")),
                ("broadcast_stdout_partial", "roma-broadcast", subprocess.CompletedProcess((), 1, "DOWNLINK_PARTIAL\n", "usage\n")),
                ("broadcast_stdout_slow_partial", "roma-broadcast", subprocess.CompletedProcess((), 1, "DOWNLINK_SLOW_PARTIAL\n", "usage\n")),
                ("broadcast_stderr_transport", "roma-broadcast", subprocess.CompletedProcess((), 1, "", "DOWNLINK_TRANSPORT_OK\n")),
                ("broadcast_empty_stderr", "roma-broadcast", subprocess.CompletedProcess((), 1, "", "")),
                ("broadcast_panic", "roma-broadcast", subprocess.CompletedProcess((), 1, "", "panic: bad\n")),
            )
            for name, fail_bin, bad_res in bad_cases:
                def fake_invoke(*args, timeout=None, target=fail_bin, res=bad_res):
                    if len(args) == 2 and args[1] == "--downlink" and args[0].name == "janus-room":
                        return subprocess.CompletedProcess(
                            args, 0, "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", ""
                        )
                    if args[0].name == target:
                        return res
                    return subprocess.CompletedProcess(args, 1, "", "usage\n")

                with self.subTest(case=name), self.assertRaises(RuntimeError):
                    check.verify_gate_downlink(janus, broadcaster, fake_invoke)


class VerifyGateDownlinkDiscoveryTests(unittest.TestCase):
    def test_accepts_standalone_downlink_discovery_ok(self):
        for stdout, stderr in (
            ("DOWNLINK_DISCOVERY_OK\n", ""),
            (
                "DOWNLINK_DISCOVERY_OK\n",
                "stop by trigger\nTcpListener use of closed network connection\n",
            ),
        ):
            with self.subTest(stdout=stdout, stderr=stderr):
                check.verify_gate_downlink_discovery_output(stdout, stderr, 0)

    def test_rejects_bad_downlink_discovery_output(self):
        cases = (
            ("nonzero_exit", "DOWNLINK_DISCOVERY_OK\n", "", 1),
            ("panic_in_stderr", "DOWNLINK_DISCOVERY_OK\n", "panic: boom\n", 0),
            ("stderr_contains_discovery_ok", "DOWNLINK_DISCOVERY_OK\n", "info DOWNLINK_DISCOVERY_OK\n", 0),
            ("stderr_contains_discovery_sent", "DOWNLINK_DISCOVERY_OK\n", "DISCOVERY_SENT\n", 0),
            ("stderr_contains_downlink_ok", "DOWNLINK_DISCOVERY_OK\n", "DOWNLINK_OK\n", 0),
            ("stderr_contains_downlink_slow_ok", "DOWNLINK_DISCOVERY_OK\n", "DOWNLINK_SLOW_OK\n", 0),
            ("stderr_contains_downlink_transport_ok", "DOWNLINK_DISCOVERY_OK\n", "DOWNLINK_TRANSPORT_OK\n", 0),
            ("empty_stdout", "", "", 0),
            ("missing_newline", "DOWNLINK_DISCOVERY_OK", "", 0),
            ("crlf", "DOWNLINK_DISCOVERY_OK\r\n", "", 0),
            ("leading_extra_line", "step 1\nDOWNLINK_DISCOVERY_OK\n", "", 0),
            ("trailing_extra_line", "DOWNLINK_DISCOVERY_OK\nextra\n", "", 0),
            ("duplicate_marker", "DOWNLINK_DISCOVERY_OK\nDOWNLINK_DISCOVERY_OK\n", "", 0),
            ("substring_prefix", "PRE_DOWNLINK_DISCOVERY_OK\n", "", 0),
            ("substring_suffix", "DOWNLINK_DISCOVERY_OK_EXTRA\n", "", 0),
            ("space_suffix", "DOWNLINK_DISCOVERY_OK extra\n", "", 0),
            ("leading_space", " DOWNLINK_DISCOVERY_OK\n", "", 0),
            ("vt_suffix", "DOWNLINK_DISCOVERY_OK\x0bEXTRA\n", "", 0),
            ("ls_suffix", "DOWNLINK_DISCOVERY_OK\u2028EXTRA\n", "", 0),
            ("wrong_r75_markers", "DOWNLINK_SLOW_OK\nDOWNLINK_TRANSPORT_OK\nDOWNLINK_OK\n", "", 0),
        )
        for name, stdout, stderr, code in cases:
            with self.subTest(case=name), self.assertRaises(RuntimeError):
                check.verify_gate_downlink_discovery_output(stdout, stderr, code)

    def test_verify_gate_downlink_discovery_invokes_expected_commands_and_rejects_bad_args(self):
        calls = []

        def fake_invoke(*args, timeout=None):
            calls.append((args, timeout))
            if len(args) == 2 and args[1] == "--downlink-discovery" and args[0].name == "janus-room":
                return subprocess.CompletedProcess(args, 0, "DOWNLINK_DISCOVERY_OK\n", "")
            return subprocess.CompletedProcess(args, 1, "", "usage error\n")

        with tempfile.TemporaryDirectory() as tmp:
            janus = Path(tmp) / "janus-room"
            broadcaster = Path(tmp) / "roma-broadcast"
            janus.write_text("#!/bin/sh\n", encoding="utf-8")
            broadcaster.write_text("#!/bin/sh\n", encoding="utf-8")
            check.verify_gate_downlink_discovery(janus, broadcaster, fake_invoke)

        self.assertEqual(len(calls), 20)
        self.assertEqual(calls[0][0], (janus, "--downlink-discovery"))
        self.assertGreaterEqual(calls[0][1], 120)
        self.assertEqual(
            [c[0] for c in calls[1:9]],
            [
                (janus, "--downlink-discovery", "--unexpected"),
                (janus, "--downlink-discovery", "extra"),
                (janus, "--downlink-discovery", "--downlink-discovery"),
                (janus, "--downlink-discovery", "--downlink"),
                (janus, "--downlink", "--downlink-discovery"),
                (janus, "--downlink-discovery=1"),
                (janus, "--downlink=1"),
                (janus, "--downlink", "--downlink"),
            ],
        )
        self.assertEqual(
            [c[0] for c in calls[9:]],
            [
                (broadcaster, "--downlink-discovery"),
                (broadcaster, "--downlink-discovery", "127.0.0.1:1001", "127.0.0.1:1002"),
                (broadcaster, "--downlink-discovery", "127.0.0.1:1001", "127.0.0.1:1002", "127.0.0.1:1003", "127.0.0.1:1004"),
                (broadcaster, "--downlink-discovery", "127.0.0.1:1001", "127.0.0.1:1001", "127.0.0.1:1003"),
                (broadcaster, "--downlink-discovery", "192.0.2.1:9100", "127.0.0.1:1002", "127.0.0.1:1003"),
                (broadcaster, "--downlink-discovery", "127.0.0.1:0", "127.0.0.1:1002", "127.0.0.1:1003"),
                (broadcaster, "--downlink-discovery", "127.0.0.1:09100", "127.0.0.1:1002", "127.0.0.1:1003"),
                (broadcaster, "--downlink-discovery=127.0.0.1:1001", "127.0.0.1:1002", "127.0.0.1:1003"),
                (broadcaster, "--downlink-discovery", "--downlink-discovery", "127.0.0.1:1001", "127.0.0.1:1002", "127.0.0.1:1003"),
                (broadcaster, "--downlink-discovery", "--downlink", "127.0.0.1:1001", "127.0.0.1:1002", "127.0.0.1:1003"),
                (broadcaster, "--downlink-discovery", "127.0.0.1:1001,127.0.0.1:1002,127.0.0.1:1003"),
            ],
        )

    def test_verify_gate_downlink_discovery_rejects_missing_binaries_and_accepted_bad_args(self):
        with tempfile.TemporaryDirectory() as tmp:
            janus = Path(tmp) / "janus-room"
            broadcaster = Path(tmp) / "roma-broadcast"
            with self.assertRaises(RuntimeError):
                check.verify_gate_downlink_discovery(janus, broadcaster, lambda *a, **kw: None)

            janus.write_text("#!/bin/sh\n", encoding="utf-8")
            with self.assertRaises(RuntimeError):
                check.verify_gate_downlink_discovery(janus, broadcaster, lambda *a, **kw: None)

            broadcaster.write_text("#!/bin/sh\n", encoding="utf-8")
            bad_cases = (
                ("janus_extra_exit_zero", "janus-room", subprocess.CompletedProcess((), 0, "", "usage\n")),
                ("janus_extra_stdout_discovery", "janus-room", subprocess.CompletedProcess((), 1, "DOWNLINK_DISCOVERY_OK\n", "usage\n")),
                ("janus_extra_stdout_downlink", "janus-room", subprocess.CompletedProcess((), 1, "DOWNLINK_OK\n", "usage\n")),
                ("janus_extra_stderr_discovery", "janus-room", subprocess.CompletedProcess((), 1, "", "DOWNLINK_DISCOVERY_OK\n")),
                ("janus_extra_empty_stderr", "janus-room", subprocess.CompletedProcess((), 1, "", "")),
                ("janus_extra_panic", "janus-room", subprocess.CompletedProcess((), 1, "", "panic: bad\n")),
                ("broadcast_exit_zero", "roma-broadcast", subprocess.CompletedProcess((), 0, "", "usage\n")),
                ("broadcast_stdout_sent", "roma-broadcast", subprocess.CompletedProcess((), 1, "DISCOVERY_SENT\n", "usage\n")),
                ("broadcast_stderr_sent", "roma-broadcast", subprocess.CompletedProcess((), 1, "", "DISCOVERY_SENT\n")),
                ("broadcast_stderr_discovery_ok", "roma-broadcast", subprocess.CompletedProcess((), 1, "", "DOWNLINK_DISCOVERY_OK\n")),
                ("broadcast_empty_stderr", "roma-broadcast", subprocess.CompletedProcess((), 1, "", "")),
                ("broadcast_panic", "roma-broadcast", subprocess.CompletedProcess((), 1, "", "panic: bad\n")),
            )
            for name, fail_bin, bad_res in bad_cases:
                def fake_invoke(*args, timeout=None, target=fail_bin, res=bad_res):
                    if len(args) == 2 and args[1] == "--downlink-discovery" and args[0].name == "janus-room":
                        return subprocess.CompletedProcess(args, 0, "DOWNLINK_DISCOVERY_OK\n", "")
                    if args[0].name == target:
                        return res
                    return subprocess.CompletedProcess(args, 1, "", "usage\n")

                with self.subTest(case=name), self.assertRaises(RuntimeError):
                    check.verify_gate_downlink_discovery(janus, broadcaster, fake_invoke)


class VerifyJanusHelpTests(unittest.TestCase):
    def test_accepts_zero_exit_help_on_stdout_or_stderr(self):
        with tempfile.TemporaryDirectory() as tmp:
            janus = Path(tmp) / "janus-room"
            janus.write_text("#!/bin/sh\n", encoding="utf-8")
            for stdout, stderr in (
                ("Usage of janus-room:\n  --guild string\n", ""),
                ("", "Usage of janus-room:\n  --guild string\n"),
            ):
                calls = []

                def fake_invoke(*args, timeout=None, out=stdout, err=stderr):
                    calls.append((args, timeout))
                    return subprocess.CompletedProcess(args, 0, out, err)

                with self.subTest(stdout=bool(stdout)):
                    check.verify_janus_help(janus, fake_invoke)
                    self.assertEqual(calls, [((janus, "--help"), 15)])

    def test_rejects_bad_help_behavior(self):
        with tempfile.TemporaryDirectory() as tmp:
            missing = Path(tmp) / "janus-room"
            with self.assertRaises(RuntimeError):
                check.verify_janus_help(missing, lambda *a, **kw: None)

            janus = Path(tmp) / "janus-room"
            janus.write_text("#!/bin/sh\n", encoding="utf-8")
            cases = (
                ("nonzero_exit", 1, "", "Usage\n"),
                ("empty_output", 0, "", "   \n"),
                ("panic_stderr", 0, "Usage\n", "panic: bad\n"),
                ("leaked_guild_ok", 0, "Usage\nGUILD_OK\n", ""),
                ("leaked_downlink_ok", 0, "DOWNLINK_OK\n", ""),
                ("leaked_downlink_slow_ok", 0, "DOWNLINK_SLOW_OK\n", ""),
                ("leaked_downlink_transport_ok", 0, "DOWNLINK_TRANSPORT_OK\n", ""),
                ("leaked_downlink_discovery_ok", 0, "DOWNLINK_DISCOVERY_OK\n", ""),
                ("leaked_discovery_sent", 0, "DISCOVERY_SENT\n", ""),
                ("leaked_sid_ok", 0, "SID_OK 7\n", ""),
                ("leaked_multi_sid_ok", 0, "MULTI_SID_OK 1 7\n", ""),
            )
            for name, code, out, err in cases:
                with self.subTest(case=name), self.assertRaises(RuntimeError):
                    check.verify_janus_help(
                        janus,
                        lambda *a, timeout=None, c=code, o=out, e=err: subprocess.CompletedProcess(a, c, o, e),
                    )


class VerifyGuildDemoTests(unittest.TestCase):
    VALID_OUTPUT = (
        "本地公会 72 · 同号房间隔离 · 跨服申请、离线审批与空闲回收重载\n"
        "阶段 1（setup）：同号房间/公会 72 隔离、跨服建会与申请完成 · 公会空闲释放版本 3\n"
        "阶段 2（approve）：会长重连离线审批、满员拒绝与幂等复批完成 · 公会空闲释放版本 4\n"
        "阶段 3（restore）：空闲释放后冷恢复核对版本 4 与可见性完成 · 公会空闲释放版本 4\n"
        "完成 · 公会 72 · 同号房间隔离、跨服审批与冷恢复核对通过 · 最终保存版本 4\n"
        "GUILD_OK\n"
    )

    def test_accepts_valid_guild_output(self):
        check.verify_guild_demo_output(self.VALID_OUTPUT, "", 0)

    def test_rejects_bad_guild_output(self):
        cases = (
            ("nonzero_exit", self.VALID_OUTPUT, "", 1),
            ("panic_stderr", self.VALID_OUTPUT, "panic: boom\n", 0),
            ("empty_stdout", "", "", 0),
            ("missing_newline", self.VALID_OUTPUT[:-1], "", 0),
            ("crlf", self.VALID_OUTPUT.replace("\n", "\r\n"), "", 0),
            ("not_final_marker", self.VALID_OUTPUT + "trailing\n", "", 0),
            ("duplicate_marker", self.VALID_OUTPUT + "GUILD_OK\n", "", 0),
            ("missing_idle_3", self.VALID_OUTPUT.replace("公会空闲释放版本 3", "公会空闲释放版本 2"), "", 0),
            ("missing_restore", self.VALID_OUTPUT.replace("阶段 3（restore）", "阶段 3"), "", 0),
            ("missing_saved_4", self.VALID_OUTPUT.replace("最终保存版本 4", "最终保存版本 3"), "", 0),
            ("swapped_order", "\n".join(reversed(self.VALID_OUTPUT.splitlines())) + "\n", "", 0),
        )
        for name, out, err, code in cases:
            with self.subTest(case=name), self.assertRaises(RuntimeError):
                check.verify_guild_demo_output(out, err, code)

    def test_verify_guild_demo_invokes_expected_commands_and_rejects_bad_args(self):
        calls = []
        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            roma = pkg / "roma-room"
            janus = pkg / "janus-room"
            run_py = pkg / "run.py"
            roma.write_text("#!/bin/sh\n", encoding="utf-8")
            janus.write_text("#!/bin/sh\n", encoding="utf-8")
            run_py.write_text("", encoding="utf-8")
            launcher = [sys.executable, "-I", run_py]

            def fake_invoke(*args, timeout=None):
                calls.append((args, timeout))
                if list(args[:3]) == launcher and len(args) == 4 and args[3] == "--guild":
                    return subprocess.CompletedProcess(args, 0, self.VALID_OUTPUT, "")
                if list(args[:3]) == launcher and len(args) > 4:
                    return subprocess.CompletedProcess(args, 2, "", "usage error\n")
                return subprocess.CompletedProcess(args, 1, "", "usage error\n")

            check.verify_guild_demo(launcher, pkg, fake_invoke)

        # 12 conflict checks + 1 happy run + 7 bad janus args + 4 bad roma args = 24
        self.assertEqual(len(calls), 24)
        happy = calls[12]
        self.assertEqual(happy[0], (*launcher, "--guild"))
        self.assertGreaterEqual(happy[1], 180)
        self.assertEqual(calls[13][0], (janus, "--guild"))
        self.assertEqual(calls[20][0], (roma, "--guild", "--unexpected"))

    def test_verify_guild_demo_rejects_missing_binaries_and_accepted_bad_args(self):
        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            run_py = pkg / "run.py"
            launcher = [sys.executable, "-I", run_py]
            with self.assertRaises(RuntimeError):
                check.verify_guild_demo(launcher, pkg, lambda *a, **kw: None)

            roma = pkg / "roma-room"
            roma.write_text("#!/bin/sh\n", encoding="utf-8")
            with self.assertRaises(RuntimeError):
                check.verify_guild_demo(launcher, pkg, lambda *a, **kw: None)

            janus = pkg / "janus-room"
            janus.write_text("#!/bin/sh\n", encoding="utf-8")

            bad_cases = (
                ("conflict_exit_1", "conflict", subprocess.CompletedProcess((), 1, "", "err\n")),
                ("conflict_stdout", "conflict", subprocess.CompletedProcess((), 2, "oops\n", "err\n")),
                ("janus_exit_0", "janus", subprocess.CompletedProcess((), 0, "", "err\n")),
                ("janus_stdout", "janus", subprocess.CompletedProcess((), 1, "GUILD_OK\n", "err\n")),
                ("janus_panic", "janus", subprocess.CompletedProcess((), 1, "", "panic: bad\n")),
                ("roma_exit_0", "roma", subprocess.CompletedProcess((), 0, "", "err\n")),
                ("roma_stdout", "roma", subprocess.CompletedProcess((), 1, "READY 127.0.0.1:9 b\n", "err\n")),
                ("roma_panic", "roma", subprocess.CompletedProcess((), 1, "", "panic: bad\n")),
            )
            for name, kind, bad_res in bad_cases:
                def fake_invoke(*args, timeout=None, target=kind, res=bad_res):
                    if list(args[:3]) == launcher and len(args) == 4 and args[3] == "--guild":
                        return subprocess.CompletedProcess(args, 0, self.VALID_OUTPUT, "")
                    if list(args[:3]) == launcher and len(args) > 4:
                        return res if target == "conflict" else subprocess.CompletedProcess(args, 2, "", "usage\n")
                    if args[0] == janus:
                        return res if target == "janus" else subprocess.CompletedProcess(args, 1, "", "usage\n")
                    if args[0] == roma:
                        return res if target == "roma" else subprocess.CompletedProcess(args, 1, "", "usage\n")
                    raise AssertionError(f"unexpected call {args!r}")

                with self.subTest(case=name), self.assertRaises(RuntimeError):
                    check.verify_guild_demo(launcher, pkg, fake_invoke)


class VerifyDeployConfigBundleTests(unittest.TestCase):
    VALID_OUTPUT = "multi-service config bundle self-check passed\nBUNDLE_OK\n"

    def test_accepts_valid_bundle_output_and_previews(self):
        check.verify_deploy_config_bundle_output(self.VALID_OUTPUT, "", 0)
        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            reg = pkg / "registry"
            reg.mkdir()
            for name in check._REGISTRY_FILES:
                (reg / name).write_text("# stub\n", encoding="utf-8")
            calls = []

            def fake_invoke(*args, timeout=None):
                calls.append((args, timeout))
                if len(args) == 3:
                    return subprocess.CompletedProcess(args, 0, self.VALID_OUTPUT, "")
                if len(args) == 5 and args[3] == "--mode" and args[4] in ("default", "extended"):
                    return subprocess.CompletedProcess(args, 0, '{"mode": "' + args[4] + '"}\n', "")
                return subprocess.CompletedProcess(args, 2, "", "usage error\n")

            check.verify_deploy_config_bundle(pkg, fake_invoke)
            self.assertEqual(len(calls), 4)
            self.assertEqual(calls[0][0], (sys.executable, "-B", reg / "config_bundle.py"))
            self.assertEqual(calls[1][0], (sys.executable, "-B", reg / "config_bundle.py", "--mode", "default"))
            self.assertEqual(calls[2][0], (sys.executable, "-B", reg / "config_bundle.py", "--mode", "extended"))
            self.assertEqual(calls[3][0], (sys.executable, "-B", reg / "config_bundle.py", "--unexpected"))

    def test_rejects_bad_bundle_output_or_preview(self):
        for name, out, err, code in (
            ("nonzero_exit", self.VALID_OUTPUT, "", 1),
            ("missing_marker", "ok\n", "", 0),
            ("duplicate_marker", self.VALID_OUTPUT + "BUNDLE_OK\n", "", 0),
            ("traceback", self.VALID_OUTPUT, "Traceback\n", 0),
        ):
            with self.subTest(case=name), self.assertRaises(RuntimeError):
                check.verify_deploy_config_bundle_output(out, err, code)

        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            reg = pkg / "registry"
            reg.mkdir()
            for name in check._REGISTRY_FILES:
                (reg / name).write_text("# stub\n", encoding="utf-8")

            def leaked_preview(*args, timeout=None):
                if len(args) == 3:
                    return subprocess.CompletedProcess(args, 0, self.VALID_OUTPUT, "")
                if len(args) == 5 and args[4] == "default":
                    return subprocess.CompletedProcess(args, 0, "-----" + "BEGIN PRIVATE KEY" + "-----\n", "")
                return subprocess.CompletedProcess(args, 2, "", "usage\n")

            with self.assertRaises(RuntimeError):
                check.verify_deploy_config_bundle(pkg, leaked_preview)


class VerifyDeployConfigCheckTests(unittest.TestCase):
    VALID_OUTPUT = (
        "双不可变 Secret 挂载与精确键集校验通过\n"
        "反例拒检通过\n"
        "CONFIG_OK\n"
    )

    def test_accepts_valid_config_check_output(self):
        check.verify_deploy_config_check_output(self.VALID_OUTPUT, "", 0)

    def test_rejects_bad_config_check_output(self):
        cases = (
            ("nonzero_exit", self.VALID_OUTPUT, "", 1),
            ("traceback_stderr", self.VALID_OUTPUT, "Traceback (most recent call last):\n", 0),
            ("panic_stderr", self.VALID_OUTPUT, "panic: bad\n", 0),
            ("empty_stdout", "", "", 0),
            ("missing_newline", self.VALID_OUTPUT[:-1], "", 0),
            ("crlf", self.VALID_OUTPUT.replace("\n", "\r\n"), "", 0),
            ("not_final_marker", self.VALID_OUTPUT + "extra\n", "", 0),
            ("duplicate_marker", self.VALID_OUTPUT + "CONFIG_OK\n", "", 0),
            ("missing_marker", "ok\n", "", 0),
        )
        for name, out, err, code in cases:
            with self.subTest(case=name), self.assertRaises(RuntimeError):
                check.verify_deploy_config_check_output(out, err, code)

    def test_verify_deploy_config_check_invokes_script_and_rejects_missing_deps(self):
        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            reg = pkg / "registry"
            reg.mkdir()
            with self.assertRaises(RuntimeError):
                check.verify_deploy_config_check(pkg, lambda *a, **kw: None)

            for name in check._REGISTRY_FILES:
                (reg / name).write_text("# stub\n", encoding="utf-8")

            calls = []

            def fake_invoke(*args, timeout=None):
                calls.append((args, timeout))
                if len(args) == 3:
                    return subprocess.CompletedProcess(args, 0, self.VALID_OUTPUT, "")
                return subprocess.CompletedProcess(args, 2, "", "usage error\n")

            check.verify_deploy_config_check(pkg, fake_invoke)
            self.assertEqual(len(calls), 2)
            self.assertEqual(calls[0][0], (sys.executable, "-B", reg / "config_check.py"))
            self.assertEqual(calls[1][0], (sys.executable, "-B", reg / "config_check.py", "--unexpected"))

            for name, bad_res in (
                ("bad_arg_exit_0", subprocess.CompletedProcess((), 0, "", "usage\n")),
                ("bad_arg_marker", subprocess.CompletedProcess((), 2, "CONFIG_OK\n", "usage\n")),
                ("bad_arg_empty_stderr", subprocess.CompletedProcess((), 2, "", "")),
                ("bad_arg_traceback", subprocess.CompletedProcess((), 1, "", "Traceback\n")),
            ):
                def failing_invoke(*args, timeout=None, res=bad_res):
                    if len(args) == 3:
                        return subprocess.CompletedProcess(args, 0, self.VALID_OUTPUT, "")
                    return res

                with self.subTest(case=name), self.assertRaises(RuntimeError):
                    check.verify_deploy_config_check(pkg, failing_invoke)


class VerifyAccountTemplatesTests(unittest.TestCase):
    def _populate_valid_package(self, pkg: Path):
        account = pkg / "account"
        tmpl = account / "configs.tmpl"
        tmpl.mkdir(parents=True)
        (account / "README.md").write_text(
            "# Account\nhealth 8000, HTTP 8100, gRPC 9100\n",
            encoding="utf-8",
        )
        (tmpl / "config.yaml").write_text(
            "# migration note: old 0.0.0.0:8001 / 0.0.0.0:9001 migrated to 8100 / 9100\n"
            "server:\n"
            "  health: 0.0.0.0:8000\n"
            "  http:\n"
            '    addr: "${POD_IP}:8100"\n'
            "  grpc:\n"
            '    addr: "${POD_IP}:9100"\n'
            "data:\n"
            "  postgresql:\n"
            "    source: ${POSTGRES_SOURCE}\n"
            "  redis:\n"
            "    password: ${REDIS_PASSWORD}\n",
            encoding="utf-8",
        )
        (tmpl / "registry.yaml").write_text(
            "etcd:\n"
            "  endpoints:\n"
            "    - etcd:2379\n"
            "  password: ${ETCD_PASSWORD}\n",
            encoding="utf-8",
        )
        (tmpl / "secret.yaml").write_text(
            "token_key: ${TOKEN_KEY}\n"
            "session_key: ${SESSION_KEY}\n"
            "platform_key: ${PLATFORM_KEY}\n",
            encoding="utf-8",
        )
        (pkg / "service.example.json").write_text(
            '{"account_url": "http://127.0.0.1:8100"}\n',
            encoding="utf-8",
        )

    def test_accepts_valid_safe_account_templates(self):
        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            self._populate_valid_package(pkg)
            check.verify_account_templates(pkg)

    def test_rejects_unsafe_or_unaligned_account_templates(self):
        mutations = (
            ("configs_dir_present", lambda p: (p / "account" / "configs").mkdir()),
            ("missing_readme", lambda p: (p / "account" / "README.md").unlink()),
            ("missing_port_in_readme", lambda p: (p / "account" / "README.md").write_text("only 8000\n", encoding="utf-8")),
            ("literal_secret", lambda p: (p / "account" / "configs.tmpl" / "secret.yaml").write_text(
                "token_key: " + ("a" * 32) + "\nsession_key: ${SESSION_KEY}\nplatform_key: ${PLATFORM_KEY}\n",
                encoding="utf-8",
            )),
            ("pem_material", lambda p: (p / "account" / "configs.tmpl" / "config.yaml").write_text(
                "-----" + "BEGIN PRIVATE KEY" + "-----\nhealth: 0.0.0.0:8000\n8100\n9100\n",
                encoding="utf-8",
            )),
            ("legacy_8001_in_template", lambda p: (p / "account" / "configs.tmpl" / "config.yaml").write_text(
                "server:\n  health: 0.0.0.0:8000\n  http:\n    addr: 0.0.0.0:8001\n  grpc:\n    addr: 0.0.0.0:9100\n",
                encoding="utf-8",
            )),
            ("legacy_8001_in_service_example", lambda p: (p / "service.example.json").write_text(
                '{"account_url": "http://127.0.0.1:8001"}\n',
                encoding="utf-8",
            )),
        )
        for name, mutate in mutations:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                pkg = Path(tmp)
                self._populate_valid_package(pkg)
                mutate(pkg)
                with self.assertRaises(RuntimeError):
                    check.verify_account_templates(pkg)


class RunSubprocessAndCliTests(unittest.TestCase):
    def test_run_subprocess_preserves_crlf_and_rejects_pseudo_line_endings(self):
        with tempfile.TemporaryDirectory() as tmp:
            res = check.run_subprocess(
                [sys.executable, "-c", 'import sys; sys.stdout.buffer.write(b"DELIVERY_DIAG_OK\\r\\nDELIVERY_OK\\r\\n")'],
                cwd=tmp,
                env={"HOME": tmp, "PATH": ""},
                timeout=15,
            )
            self.assertEqual(res.stdout, "DELIVERY_DIAG_OK\r\nDELIVERY_OK\r\n")
            with self.assertRaises(check.CheckFailure):
                check.verify_player_delivery_output(res.stdout, res.stderr, res.returncode)

    def test_run_subprocess_rejects_invalid_utf8_without_echo(self):
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaises(check.CheckFailure) as ctx:
                check.run_subprocess(
                    [sys.executable, "-c", r'import sys; sys.stdout.buffer.write(b"\xffSECRET\xfe")'],
                    cwd=tmp,
                    env={"HOME": tmp, "PATH": ""},
                    timeout=15,
                )
            self.assertNotIn("SECRET", str(ctx.exception))

    def test_cli_main_emits_fixed_non_echoing_summary(self):
        with tempfile.TemporaryDirectory() as tmp:
            buf = io.StringIO()
            with mock.patch.object(check, "check", side_effect=RuntimeError("RAW-SECRET-TOKEN\nTraceback")), redirect_stderr(buf):
                rc = check.main([tmp])
            self.assertEqual(rc, 1)
            self.assertEqual(buf.getvalue(), "roomdemo check failed: unexpected verification error\n")
            self.assertNotIn("RAW-SECRET-TOKEN", buf.getvalue())

            buf = io.StringIO()
            with mock.patch.object(check, "check", side_effect=check.CheckFailure("contract", "contract file sha256 mismatch")), redirect_stderr(buf):
                rc = check.main([tmp])
            self.assertEqual(rc, 1)
            self.assertEqual(buf.getvalue(), "roomdemo check failed: contract: contract file sha256 mismatch\n")


class VerifyContractBundleTests(unittest.TestCase):
    def _populate_contract(self, pkg: Path):
        cdir = pkg / "contract"
        lines = []
        for rel in check._CONTRACT_FILES:
            data = f"content-of-{rel}\n".encode("utf-8")
            p = cdir / rel
            p.parent.mkdir(parents=True, exist_ok=True)
            p.write_bytes(data)
            lines.append(f"{hashlib.sha256(data).hexdigest()}  {rel}\n")
        (cdir / "SHA256SUMS").write_bytes("".join(lines).encode("utf-8"))
        return cdir

    def test_accepts_exact_six_file_contract_bundle(self):
        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            self._populate_contract(pkg)
            check.verify_contract_bundle(pkg)

    def test_rejects_missing_extra_reordered_symlink_escape_and_bad_hash(self):
        def rewrite_sums(cdir: Path, raw: bytes):
            (cdir / "SHA256SUMS").write_bytes(raw)

        def mutate_reordered(cdir: Path):
            lines = (cdir / "SHA256SUMS").read_text(encoding="utf-8").splitlines(keepends=True)
            lines[0], lines[1] = lines[1], lines[0]
            rewrite_sums(cdir, "".join(lines).encode("utf-8"))

        def mutate_five_files(cdir: Path):
            lines = (cdir / "SHA256SUMS").read_text(encoding="utf-8").splitlines(keepends=True)
            rewrite_sums(cdir, "".join(lines[:-1]).encode("utf-8"))

        def mutate_duplicate(cdir: Path):
            lines = (cdir / "SHA256SUMS").read_text(encoding="utf-8").splitlines(keepends=True)
            rewrite_sums(cdir, "".join(lines + [lines[0]]).encode("utf-8"))

        def mutate_uppercase_hex(cdir: Path):
            text = (cdir / "SHA256SUMS").read_text(encoding="utf-8")
            digest, rest = text.split("  ", 1)
            rewrite_sums(cdir, f"{digest.upper()}  {rest}".encode("utf-8"))

        def mutate_crlf(cdir: Path):
            text = (cdir / "SHA256SUMS").read_text(encoding="utf-8").replace("\n", "\r\n")
            rewrite_sums(cdir, text.encode("utf-8"))

        def mutate_missing_newline(cdir: Path):
            raw = (cdir / "SHA256SUMS").read_bytes()
            rewrite_sums(cdir, raw[:-1])

        def mutate_traversal(cdir: Path):
            text = (cdir / "SHA256SUMS").read_text(encoding="utf-8")
            rewrite_sums(cdir, text.replace("docs/client-frames.json", "../client-frames.json").encode("utf-8"))

        def mutate_dot_segment(cdir: Path):
            text = (cdir / "SHA256SUMS").read_text(encoding="utf-8")
            rewrite_sums(cdir, text.replace("docs/client-frames.json", "./docs/client-frames.json").encode("utf-8"))

        def mutate_abs_path(cdir: Path):
            text = (cdir / "SHA256SUMS").read_text(encoding="utf-8")
            rewrite_sums(cdir, text.replace("docs/client-frames.json", "/etc/passwd").encode("utf-8"))

        def mutate_symlink_file(cdir: Path):
            target = cdir / "docs/client-frames.md"
            outside = cdir.parent / "SECRET-OUTSIDE"
            outside.write_bytes(target.read_bytes())
            target.unlink()
            target.symlink_to(outside)

        def mutate_symlink_dir(cdir: Path):
            outside = cdir.parent / "ext-dir"
            outside.mkdir()
            (cdir / "extra").symlink_to(outside)

        cases = (
            ("missing_contract_dir", lambda c: (c.rename(c.parent / "moved"))),
            ("missing_sums", lambda c: (c / "SHA256SUMS").unlink()),
            ("reordered_sums", mutate_reordered),
            ("five_files_only", mutate_five_files),
            ("duplicate_entry", mutate_duplicate),
            ("uppercase_hex", mutate_uppercase_hex),
            ("crlf_sums", mutate_crlf),
            ("missing_newline", mutate_missing_newline),
            ("traversal_entry", mutate_traversal),
            ("dot_segment_entry", mutate_dot_segment),
            ("abs_path_entry", mutate_abs_path),
            ("extra_file_on_disk", lambda c: (c / "docs/extra.txt").write_text("SECRET-EXTRA", encoding="utf-8")),
            ("extra_empty_dir", lambda c: (c / "extra-dir").mkdir()),
            ("missing_file_on_disk", lambda c: (c / "packet/packet.proto").unlink()),
            ("sha_mismatch", lambda c: (c / "packet/packet.proto").write_text("SECRET-TAMPERED\n", encoding="utf-8")),
            ("symlink_file", mutate_symlink_file),
            ("symlink_dir", mutate_symlink_dir),
        )
        for name, mutate in cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                pkg = Path(tmp)
                cdir = self._populate_contract(pkg)
                mutate(cdir)
                with self.assertRaises(check.CheckFailure) as ctx:
                    check.verify_contract_bundle(pkg)
                msg = str(ctx.exception)
                for leaked in ("SECRET-EXTRA", "SECRET-TAMPERED", "SECRET-OUTSIDE"):
                    self.assertNotIn(leaked, msg)


class VerifyStartupCheckTests(unittest.TestCase):
    VALID_OUTPUT = "".join(f"startup ok: {t}\n" for t in check._STARTUP_TARGETS) + "STARTUP_OK\n"

    def _populate_startup(self, pkg: Path):
        sdir = pkg / "startup"
        sdir.mkdir()
        (sdir / "check.py").write_text("# stub\n", encoding="utf-8")
        for target in check._STARTUP_TARGETS:
            (sdir / target).write_text("#!/bin/sh\n", encoding="utf-8")
        return sdir

    def test_accepts_exact_eight_targets_and_startup_ok(self):
        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            sdir = self._populate_startup(pkg)
            calls = []

            def fake_invoke(*args, timeout=None):
                calls.append((args, timeout))
                if len(args) == 3:
                    return subprocess.CompletedProcess(args, 0, self.VALID_OUTPUT, "")
                return subprocess.CompletedProcess(args, 2, "", "usage\n")

            check.verify_startup_check(pkg, fake_invoke)
            self.assertEqual(calls[0][0], (sys.executable, "-B", sdir / "check.py"))
            self.assertEqual(calls[1][0], (sys.executable, "-B", sdir / "check.py", "--unexpected"))

    def test_rejects_bad_startup_outputs_and_missing_files(self):
        lines = self.VALID_OUTPUT.splitlines()
        bad_outputs = (
            ("missing_target", "\n".join(lines[1:]) + "\n", "", 0),
            ("duplicate_target", "\n".join([lines[0], *lines]) + "\n", "", 0),
            ("reordered_targets", "\n".join([lines[1], lines[0], *lines[2:]]) + "\n", "", 0),
            ("extra_line", self.VALID_OUTPUT + "extra\n", "", 0),
            ("pseudo_suffix", "\n".join(lines[:-1] + ["STARTUP_OK_EXTRA"]) + "\n", "", 0),
            ("crlf", self.VALID_OUTPUT.replace("\n", "\r\n"), "", 0),
            ("nonzero_exit", self.VALID_OUTPUT, "", 1),
            ("traceback", self.VALID_OUTPUT, "Traceback\n", 0),
            ("panic", self.VALID_OUTPUT, "panic: boom\n", 0),
        )
        for name, out, err, code in bad_outputs:
            with self.subTest(case=name), self.assertRaises(check.CheckFailure):
                check.verify_startup_check_output(out, err, code)

        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            sdir = self._populate_startup(pkg)
            (sdir / "mercury").unlink()
            with self.assertRaises(check.CheckFailure):
                check.verify_startup_check(pkg, lambda *a, **kw: None)

        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            sdir = self._populate_startup(pkg)
            outside = pkg / "ext"
            outside.write_text("#!/bin/sh\n", encoding="utf-8")
            (sdir / "room").unlink()
            (sdir / "room").symlink_to(outside)
            with self.assertRaises(check.CheckFailure):
                check.verify_startup_check(pkg, lambda *a, **kw: None)

        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            self._populate_startup(pkg)

            def bad_arg_invoke(*args, timeout=None):
                if len(args) == 3:
                    return subprocess.CompletedProcess(args, 0, self.VALID_OUTPUT, "")
                return subprocess.CompletedProcess(args, 0, "", "usage\n")

            with self.assertRaises(check.CheckFailure):
                check.verify_startup_check(pkg, bad_arg_invoke)


class VerifyGuildHealthTests(unittest.TestCase):
    VALID_OUTPUT = (
        "本地公会 72 · 专库独立健康、降级隔离与恢复演示\n"
        "降级隔离与房间保活通过\n"
        "完成 · 公会 72 · 专库降级隔离、同连接房间保活与恢复核对通过\n"
        "GUILD_HEALTH_OK\n"
    )

    def test_accepts_valid_guild_health_and_checks_conflicts(self):
        check.verify_guild_health_output(self.VALID_OUTPUT, "", 0)
        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            roma = pkg / "roma-room"
            janus = pkg / "janus-room"
            run_py = pkg / "run.py"
            roma.write_text("#!/bin/sh\n", encoding="utf-8")
            janus.write_text("#!/bin/sh\n", encoding="utf-8")
            run_py.write_text("", encoding="utf-8")
            launcher = [sys.executable, "-I", run_py]
            calls = []

            def fake_invoke(*args, timeout=None):
                calls.append(args)
                if list(args[:3]) == launcher and len(args) == 4 and args[3] == "--guild-health":
                    return subprocess.CompletedProcess(args, 0, self.VALID_OUTPUT, "")
                if list(args[:3]) == launcher and len(args) > 4:
                    return subprocess.CompletedProcess(args, 2, "", "usage\n")
                return subprocess.CompletedProcess(args, 1, "", "usage\n")

            check.verify_guild_health(launcher, pkg, fake_invoke)
            # 14 conflicts + 1 happy + 3 bad janus + 3 bad roma = 21
            self.assertEqual(len(calls), 21)

    def test_rejects_bad_guild_health_output(self):
        lines = self.VALID_OUTPUT.splitlines()
        bad_cases = (
            ("nonzero_exit", self.VALID_OUTPUT, "", 1),
            ("panic", self.VALID_OUTPUT, "panic: boom\n", 0),
            ("crlf", self.VALID_OUTPUT.replace("\n", "\r\n"), "", 0),
            ("missing_banner", "\n".join(lines[1:]) + "\n", "", 0),
            ("missing_done", "\n".join([lines[0], lines[1], lines[3]]) + "\n", "", 0),
            ("not_final", self.VALID_OUTPUT + "extra\n", "", 0),
            ("duplicate_ok", self.VALID_OUTPUT + "GUILD_HEALTH_OK\n", "", 0),
            ("pseudo_suffix", "\n".join(lines[:-1] + ["GUILD_HEALTH_OK_EXTRA"]) + "\n", "", 0),
        )
        for name, out, err, code in bad_cases:
            with self.subTest(case=name), self.assertRaises(check.CheckFailure):
                check.verify_guild_health_output(out, err, code)


class VerifyMercuryDemoTests(unittest.TestCase):
    VALID_OUTPUT = "dual uid guild and desync recovery OK\nMERCURY_OK\n"

    def test_accepts_valid_mercury_output_and_checks_conflicts(self):
        check.verify_mercury_demo_output("MERCURY_OK\n", "", 0)
        check.verify_mercury_demo_output(self.VALID_OUTPUT, "", 0)
        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            (pkg / "roma-room").write_text("#!/bin/sh\n", encoding="utf-8")
            (pkg / "janus-room").write_text("#!/bin/sh\n", encoding="utf-8")
            frames = pkg / "contract" / "docs" / "client-frames.json"
            frames.parent.mkdir(parents=True)
            frames.write_text("{}", encoding="utf-8")
            run_py = pkg / "run.py"
            run_py.write_text("", encoding="utf-8")
            launcher = [sys.executable, "-I", run_py]
            calls = []

            def fake_invoke(*args, timeout=None):
                calls.append(args)
                if list(args[:3]) == launcher and len(args) == 4 and args[3] == "--mercury":
                    return subprocess.CompletedProcess(args, 0, self.VALID_OUTPUT, "")
                return subprocess.CompletedProcess(args, 2, "", "usage\n")

            check.verify_mercury_demo(launcher, pkg, fake_invoke)
            # 14 conflicts + 1 happy = 15
            self.assertEqual(len(calls), 15)

    def test_rejects_bad_mercury_output_and_symlink_frames(self):
        for name, out, err, code in (
            ("nonzero_exit", self.VALID_OUTPUT, "", 1),
            ("panic", self.VALID_OUTPUT, "panic: boom\n", 0),
            ("crlf", self.VALID_OUTPUT.replace("\n", "\r\n"), "", 0),
            ("not_final", self.VALID_OUTPUT + "extra\n", "", 0),
            ("duplicate", self.VALID_OUTPUT + "MERCURY_OK\n", "", 0),
            ("pseudo_suffix", "MERCURY_OK_EXTRA\n", "", 0),
        ):
            with self.subTest(case=name), self.assertRaises(check.CheckFailure):
                check.verify_mercury_demo_output(out, err, code)

        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            (pkg / "roma-room").write_text("#!/bin/sh\n", encoding="utf-8")
            (pkg / "janus-room").write_text("#!/bin/sh\n", encoding="utf-8")
            outside = pkg / "frames.json"
            outside.write_text("{}", encoding="utf-8")
            frames = pkg / "contract" / "docs" / "client-frames.json"
            frames.parent.mkdir(parents=True)
            frames.symlink_to(outside)
            with self.assertRaises(check.CheckFailure):
                check.verify_mercury_demo([sys.executable, "-I", pkg / "run.py"], pkg, lambda *a, **kw: None)


class VerifyPlayerProgressionTests(unittest.TestCase):
    def test_accepts_zero_and_legal_nonzero_warnings(self):
        check.verify_player_progression_output("PROGRESSION WARNINGS 0\n", "", 0)
        nonzero = (
            "升级材料上限不足 hero=1 from=1 to=2 item=3 need=20 max=19\n"
            "升级材料上限不足 hero=2 from=2 to=3 item=3 need=50 max=19\n"
            "PROGRESSION WARNINGS 2\n"
        )
        check.verify_player_progression_output(nonzero, "", 0)
        numeric_order = (
            "升级材料上限不足 hero=1 from=1 to=2 item=2 need=20 max=19\n"
            "升级材料上限不足 hero=1 from=1 to=2 item=10 need=25 max=19\n"
            "升级材料上限不足 hero=1 from=9 to=10 item=3 need=30 max=19\n"
            "升级材料上限不足 hero=2 from=1 to=2 item=3 need=40 max=19\n"
            "升级材料上限不足 hero=10 from=0 to=1 item=1 need=1 max=0\n"
            "PROGRESSION WARNINGS 5\n"
        )
        check.verify_player_progression_output(numeric_order, "", 0)

    def test_rejects_bad_progression_output_and_extra_args(self):
        bad_cases = (
            ("nonzero_exit", "PROGRESSION WARNINGS 0\n", "", 1),
            ("panic", "PROGRESSION WARNINGS 0\n", "panic: boom\n", 0),
            ("pseudo_suffix", "PROGRESSION WARNINGS 0 OK\n", "", 0),
            ("leading_zero", "PROGRESSION WARNINGS 00\n", "", 0),
            ("negative", "PROGRESSION WARNINGS -1\n", "", 0),
            ("count_mismatch", "PROGRESSION WARNINGS 1\n", "", 0),
            ("extra_warning", "升级材料上限不足 hero=1 from=1 to=2 item=3 need=20 max=19\nPROGRESSION WARNINGS 0\n", "", 0),
            ("bad_warning_line", "unexpected\nPROGRESSION WARNINGS 1\n", "", 0),
            ("trailing_line", "PROGRESSION WARNINGS 0\nextra\n", "", 0),
            ("crlf", "PROGRESSION WARNINGS 0\r\n", "", 0),
            ("missing_newline", "PROGRESSION WARNINGS 0", "", 0),
            (
                "duplicate_line",
                "升级材料上限不足 hero=1 from=1 to=2 item=3 need=20 max=19\n"
                "升级材料上限不足 hero=1 from=1 to=2 item=3 need=20 max=19\n"
                "PROGRESSION WARNINGS 2\n",
                "",
                0,
            ),
            (
                "duplicate_key_diff_amounts",
                "升级材料上限不足 hero=1 from=1 to=2 item=3 need=20 max=19\n"
                "升级材料上限不足 hero=1 from=1 to=2 item=3 need=25 max=19\n"
                "PROGRESSION WARNINGS 2\n",
                "",
                0,
            ),
            (
                "out_of_order_hero",
                "升级材料上限不足 hero=2 from=1 to=2 item=3 need=20 max=19\n"
                "升级材料上限不足 hero=1 from=1 to=2 item=3 need=20 max=19\n"
                "PROGRESSION WARNINGS 2\n",
                "",
                0,
            ),
            (
                "out_of_order_hero_numeric",
                "升级材料上限不足 hero=10 from=1 to=2 item=3 need=20 max=19\n"
                "升级材料上限不足 hero=2 from=1 to=2 item=3 need=20 max=19\n"
                "PROGRESSION WARNINGS 2\n",
                "",
                0,
            ),
            (
                "out_of_order_to",
                "升级材料上限不足 hero=1 from=2 to=3 item=3 need=20 max=19\n"
                "升级材料上限不足 hero=1 from=1 to=2 item=3 need=20 max=19\n"
                "PROGRESSION WARNINGS 2\n",
                "",
                0,
            ),
            (
                "out_of_order_to_numeric",
                "升级材料上限不足 hero=1 from=9 to=10 item=3 need=20 max=19\n"
                "升级材料上限不足 hero=1 from=1 to=2 item=3 need=20 max=19\n"
                "PROGRESSION WARNINGS 2\n",
                "",
                0,
            ),
            (
                "out_of_order_item",
                "升级材料上限不足 hero=1 from=1 to=2 item=4 need=20 max=19\n"
                "升级材料上限不足 hero=1 from=1 to=2 item=3 need=20 max=19\n"
                "PROGRESSION WARNINGS 2\n",
                "",
                0,
            ),
            (
                "out_of_order_item_numeric",
                "升级材料上限不足 hero=1 from=1 to=2 item=10 need=20 max=19\n"
                "升级材料上限不足 hero=1 from=1 to=2 item=2 need=20 max=19\n"
                "PROGRESSION WARNINGS 2\n",
                "",
                0,
            ),
            (
                "non_adjacent_skip",
                "升级材料上限不足 hero=1 from=1 to=3 item=3 need=20 max=19\n"
                "PROGRESSION WARNINGS 1\n",
                "",
                0,
            ),
            (
                "non_adjacent_same",
                "升级材料上限不足 hero=1 from=2 to=2 item=3 need=20 max=19\n"
                "PROGRESSION WARNINGS 1\n",
                "",
                0,
            ),
            (
                "non_adjacent_reverse",
                "升级材料上限不足 hero=1 from=3 to=2 item=3 need=20 max=19\n"
                "PROGRESSION WARNINGS 1\n",
                "",
                0,
            ),
            (
                "need_equals_max",
                "升级材料上限不足 hero=1 from=1 to=2 item=3 need=19 max=19\n"
                "PROGRESSION WARNINGS 1\n",
                "",
                0,
            ),
            (
                "need_less_than_max",
                "升级材料上限不足 hero=1 from=1 to=2 item=3 need=18 max=19\n"
                "PROGRESSION WARNINGS 1\n",
                "",
                0,
            ),
        )
        for name, out, err, code in bad_cases:
            with self.subTest(case=name):
                with self.assertRaises(check.CheckFailure) as ctx:
                    check.verify_player_progression_output(out, err, code)
                msg = str(ctx.exception)
                self.assertNotIn("升级材料上限不足", msg)
                self.assertNotIn("unexpected", msg)

        with tempfile.TemporaryDirectory() as tmp:
            binary = Path(tmp) / "roma-player"
            binary.write_text("#!/bin/sh\n", encoding="utf-8")
            calls = []

            def ok_invoke(*args, timeout=None):
                calls.append(args)
                if len(args) == 2:
                    return subprocess.CompletedProcess(args, 0, "PROGRESSION WARNINGS 0\n", "")
                return subprocess.CompletedProcess(args, 1, "", "usage\n")

            check.verify_player_progression(binary, ok_invoke)
            self.assertEqual(
                calls,
                [
                    (binary, "--check-progression"),
                    (binary, "--check-progression", "--unexpected"),
                    (binary, "--check-progression", "extra"),
                    (binary, "--check-progression", "--admin"),
                ],
            )

            def bad_extra_invoke(*args, timeout=None):
                if len(args) == 2:
                    return subprocess.CompletedProcess(args, 0, "PROGRESSION WARNINGS 0\n", "")
                return subprocess.CompletedProcess(args, 1, "PROGRESSION WARNINGS 0\n", "usage\n")

            with self.assertRaises(check.CheckFailure):
                check.verify_player_progression(binary, bad_extra_invoke)


class ScopeIsolationTests(unittest.TestCase):
    def test_r55_and_r54_do_not_invoke_new_full_only_checks(self):
        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            ok = subprocess.CompletedProcess((), 0, "ok\n", "")
            with (
                mock.patch.object(check, "verify_deploy_config_bundle"),
                mock.patch.object(check, "verify_deploy_config_check"),
                mock.patch.object(check, "_run_registry_demo_check"),
                mock.patch.object(check, "verify_contract_bundle") as m_contract,
                mock.patch.object(check, "verify_startup_check") as m_startup,
                mock.patch.object(check, "verify_player_progression") as m_prog,
                mock.patch.object(check, "verify_guild_health") as m_gh,
                mock.patch.object(check, "verify_mercury_demo") as m_merc,
                mock.patch.object(check, "verify_sid_demo") as m_sid,
                mock.patch.object(check, "verify_multi_sid_demo") as m_msid,
                mock.patch.object(check, "verify_gate_downlink_discovery") as m_disc,
            ):
                check.check(pkg, scope="r55")
                for m in (m_contract, m_startup, m_prog, m_gh, m_merc, m_sid, m_msid, m_disc):
                    m.assert_not_called()

            def fake_run(args, **kwargs):
                name = Path(args[0]).name if args else ""
                if name == "janus-registration":
                    if len(args) == 6 and args[-2] != args[-1]:
                        return subprocess.CompletedProcess(args, 0, "健康端点 192.0.2.8:18000 · etcd 地址 2 个\n", "")
                    return subprocess.CompletedProcess(args, 1, "", "dup\n")
                if name == "lares-notice":
                    if len(args) == 1:
                        return subprocess.CompletedProcess(
                            args,
                            0,
                            "未就绪时 HTTP 公告查询与 gRPC 管理读均被拒绝\n"
                            "健康探测恢复后 HTTP 公告查询与 gRPC 管理读均成功\n"
                            "公告空表、查询失败与恢复核对通过\n"
                            "日志脱敏核对通过\n"
                            "关闭连接后状态为 drained\n"
                            "NOTICE_OK\n",
                            "",
                        )
                    return subprocess.CompletedProcess(args, 1, "", "usage\n")
                if "--service" in args or "--inspect" in args or "--inspec" in args:
                    if str(args[-1]) == "missing.json":
                        return subprocess.CompletedProcess(args, 1, "", "配置错误\n")
                    if len(args) == 5 and Path(args[-1]).name == "service.example.json" and args[-2] in ("--service", "--inspect"):
                        return subprocess.CompletedProcess(args, 1, "", "PANTHEON_OWNER_\n")
                    return subprocess.CompletedProcess(args, 2, "", "usage\n")
                return ok

            with (
                mock.patch.object(check, "run_subprocess", side_effect=fake_run),
                mock.patch.object(check, "verify_deploy_config_bundle"),
                mock.patch.object(check, "verify_deploy_config_check"),
                mock.patch.object(check, "verify_account_templates"),
                mock.patch.object(check, "_run_registry_demo_check"),
                mock.patch.object(check, "_run_admin_and_routes_checks"),
                mock.patch.object(check, "_run_room_check"),
                mock.patch.object(check, "verify_notice_schema_cli") as m_ns,
                mock.patch.object(check, "verify_registry_cli") as m_reg,
                mock.patch.object(check, "verify_contract_bundle") as m_contract,
                mock.patch.object(check, "verify_startup_check") as m_startup,
                mock.patch.object(check, "verify_player_progression") as m_prog,
                mock.patch.object(check, "verify_guild_health") as m_gh,
                mock.patch.object(check, "verify_mercury_demo") as m_merc,
                mock.patch.object(check, "verify_sid_demo") as m_sid,
                mock.patch.object(check, "verify_multi_sid_demo") as m_msid,
                mock.patch.object(check, "verify_gate_downlink_discovery") as m_disc,
            ):
                check.check(pkg, scope="r54")
                for m in (m_ns, m_reg, m_contract, m_startup, m_prog, m_gh, m_merc, m_sid, m_msid, m_disc):
                    m.assert_not_called()


class VerifyPlayerJourneyTests(unittest.TestCase):
    VALID_LINES = (
        "本地玩家 17 · TCP 登录、通信校时与存档重载",
        "初建英雄 1 · 初始道具 3 余额 10",
        "连续心跳成功（2 次）",
        "超差拒绝后正常心跳成功",
        "礼包 1 容量不足",
        "礼包 1 开包成功 · 英雄 2 已解锁",
        "审批后本人 17，成员 82",
        "GUILD_DISABLED_ISOLATION_OK",
        "重连后本人 17，成员 82",
        "重载英雄 1 · 开包重载一致 · 重载昵称 Nova17",
        "重载后核对偏移 +30 分钟",
        "连续心跳成功（2 次）",
        "调时归零",
        "房间 72 已保存，两次登录均已保存并释放。下面使用另一份空存档。",
        "完成 · 玩家 17 · 第 1 代 · 已保存并释放",
    )
    VALID_OUTPUT = "\n".join(VALID_LINES) + "\n"

    def test_accepts_valid_player_journey_output(self):
        check.verify_player_journey_output(self.VALID_OUTPUT, "", 0)

    def test_rejects_missing_duplicate_and_non_standalone_isolation_marker(self):
        idx = self.VALID_LINES.index("GUILD_DISABLED_ISOLATION_OK")
        without_marker = "\n".join(self.VALID_LINES[:idx] + self.VALID_LINES[idx + 1:]) + "\n"
        duplicate_marker = "\n".join(
            self.VALID_LINES[:idx + 1] + ("GUILD_DISABLED_ISOLATION_OK",) + self.VALID_LINES[idx + 1:]
        ) + "\n"
        cases = (
            ("missing_marker", without_marker, "", 0),
            ("duplicate_marker", duplicate_marker, "", 0),
            ("trailing_suffix_underscore", self.VALID_OUTPUT.replace("GUILD_DISABLED_ISOLATION_OK", "GUILD_DISABLED_ISOLATION_OK_EXTRA"), "", 0),
            ("trailing_suffix_space", self.VALID_OUTPUT.replace("GUILD_DISABLED_ISOLATION_OK", "GUILD_DISABLED_ISOLATION_OK extra"), "", 0),
            ("trailing_whitespace", self.VALID_OUTPUT.replace("GUILD_DISABLED_ISOLATION_OK", "GUILD_DISABLED_ISOLATION_OK "), "", 0),
            ("leading_prefix", self.VALID_OUTPUT.replace("GUILD_DISABLED_ISOLATION_OK", "PRE_GUILD_DISABLED_ISOLATION_OK"), "", 0),
            ("leading_whitespace", self.VALID_OUTPUT.replace("GUILD_DISABLED_ISOLATION_OK", " GUILD_DISABLED_ISOLATION_OK"), "", 0),
            (
                "standalone_plus_suffixed_extra",
                "\n".join(self.VALID_LINES[:idx + 1] + ("GUILD_DISABLED_ISOLATION_OK extra",) + self.VALID_LINES[idx + 1:]) + "\n",
                "",
                0,
            ),
            ("crlf", self.VALID_OUTPUT.replace("\n", "\r\n"), "", 0),
            ("missing_newline", self.VALID_OUTPUT[:-1], "", 0),
            ("nonzero_exit", self.VALID_OUTPUT, "", 1),
            ("panic_stderr", self.VALID_OUTPUT, "panic: SECRET-BOOM\n", 0),
            ("traceback_stderr", self.VALID_OUTPUT, "Traceback (most recent call last):\n", 0),
            ("single_heartbeat_only", self.VALID_OUTPUT.replace("连续心跳成功（2 次）", "单次心跳", 1), "", 0),
            ("missing_existing_milestone", self.VALID_OUTPUT.replace("重载昵称 Nova17", "重载昵称 Other"), "", 0),
            ("wrong_final_line", self.VALID_OUTPUT + "extra\n", "", 0),
            ("duplicate_completion", self.VALID_OUTPUT.replace("调时归零", "完成 · 玩家 99"), "", 0),
        )
        for name, out, err, code in cases:
            with self.subTest(case=name), self.assertRaises(check.CheckFailure) as ctx:
                check.verify_player_journey_output(out, err, code)
            self.assertNotIn("SECRET-BOOM", str(ctx.exception))


class VerifySidDemoTests(unittest.TestCase):
    VALID_OUTPUT = (
        "本地权威选服 SID 7 · 错服 SID 1 拒绝与重连落盘演示\n"
        "SID 7 login/rename/reconnect OK\n"
        "完成 · 权威选服 SID 7 · 两次独立激活保存与错服 SID 1 零写入核对通过\n"
        "SID_OK 7\n"
    )

    def test_accepts_valid_sid_output_and_checks_conflicts_and_bad_args(self):
        check.verify_sid_demo_output(self.VALID_OUTPUT, "", 0)
        minimal = (
            "本地权威选服 SID 7 · 错服 SID 1 拒绝与重连落盘演示\n"
            "完成 · 权威选服 SID 7 · 两次独立激活保存与错服 SID 1 零写入核对通过\n"
            "SID_OK 7\n"
        )
        check.verify_sid_demo_output(minimal, "", 0)

        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            for name in ("roma-player", "lares-account", "janus-room"):
                (pkg / name).write_text("#!/bin/sh\n", encoding="utf-8")
            run_py = pkg / "run.py"
            run_py.write_text("", encoding="utf-8")
            launcher = [sys.executable, "-I", run_py]
            calls = []

            def fake_invoke(*args, timeout=None, input_text=None):
                calls.append((args, input_text))
                if list(args[:3]) == launcher and len(args) == 4 and args[3] == "--sid":
                    return subprocess.CompletedProcess(args, 0, self.VALID_OUTPUT, "")
                if list(args[:3]) == launcher and len(args) > 4:
                    return subprocess.CompletedProcess(args, 2, "", "usage\n")
                return subprocess.CompletedProcess(args, 1, "", "invalid input\n")

            check.verify_sid_demo(launcher, pkg, fake_invoke)
            # 15 conflicts + 1 happy + 4 bad lares args + 5 bad lares stdin + 4 bad janus args + 3 bad player args = 32
            self.assertEqual(len(calls), 32)

    def test_rejects_bad_sid_output_missing_binaries_symlinks_and_leaks(self):
        lines = self.VALID_OUTPUT.splitlines()
        bad_outputs = (
            ("nonzero_exit", self.VALID_OUTPUT, "", 1),
            ("panic", self.VALID_OUTPUT, "panic: SECRET-BOOM\n", 0),
            ("traceback", self.VALID_OUTPUT, "Traceback (most recent call last):\n", 0),
            ("crlf", self.VALID_OUTPUT.replace("\n", "\r\n"), "", 0),
            ("missing_newline", self.VALID_OUTPUT[:-1], "", 0),
            ("missing_banner", "\n".join(lines[1:]) + "\n", "", 0),
            ("missing_done", "\n".join([lines[0], lines[1], lines[3]]) + "\n", "", 0),
            ("wrong_sid", self.VALID_OUTPUT.replace("SID_OK 7", "SID_OK 1"), "", 0),
            ("not_final", self.VALID_OUTPUT + "extra\n", "", 0),
            ("duplicate_ok", self.VALID_OUTPUT + "SID_OK 7\n", "", 0),
            ("pseudo_suffix", "\n".join(lines[:-1] + ["SID_OK 7 extra"]) + "\n", "", 0),
            ("leaked_login_token_stdout", lines[0] + "\nlogin_token=SECRET\n" + "\n".join(lines[2:]) + "\n", "", 0),
            ("leaked_reissued_token_stderr", self.VALID_OUTPUT, "reissued_token=SECRET\n", 0),
        )
        for name, out, err, code in bad_outputs:
            with self.subTest(case=name), self.assertRaises(check.CheckFailure) as ctx:
                check.verify_sid_demo_output(out, err, code)
            self.assertNotIn("SECRET", str(ctx.exception))

        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            (pkg / "roma-player").write_text("#!/bin/sh\n", encoding="utf-8")
            (pkg / "janus-room").write_text("#!/bin/sh\n", encoding="utf-8")
            with self.assertRaises(check.CheckFailure):
                check.verify_sid_demo([sys.executable, "-I", pkg / "run.py"], pkg, lambda *a, **kw: None)

            outside = pkg / "ext-account"
            outside.write_text("#!/bin/sh\n", encoding="utf-8")
            (pkg / "lares-account").symlink_to(outside)
            with self.assertRaises(check.CheckFailure):
                check.verify_sid_demo([sys.executable, "-I", pkg / "run.py"], pkg, lambda *a, **kw: None)

        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            for name in ("roma-player", "lares-account", "janus-room"):
                (pkg / name).write_text("#!/bin/sh\n", encoding="utf-8")
            run_py = pkg / "run.py"
            run_py.write_text("", encoding="utf-8")
            launcher = [sys.executable, "-I", run_py]

            def echoing_lares(*args, timeout=None, input_text=None):
                if list(args[:3]) == launcher and len(args) == 4 and args[3] == "--sid":
                    return subprocess.CompletedProcess(args, 0, self.VALID_OUTPUT, "")
                if list(args[:3]) == launcher and len(args) > 4:
                    return subprocess.CompletedProcess(args, 2, "", "usage\n")
                if args[0].name == "lares-account" and input_text and "r73badkeymarker1" in input_text:
                    return subprocess.CompletedProcess(args, 1, "", "bad key r73badkeymarker1\n")
                return subprocess.CompletedProcess(args, 1, "", "usage\n")

            with self.assertRaises(check.CheckFailure) as ctx:
                check.verify_sid_demo(launcher, pkg, echoing_lares)
            self.assertNotIn("r73badkeymarker1", str(ctx.exception))


class VerifyMultiSidDemoTests(unittest.TestCase):
    VALID_OUTPUT = (
        "本地多服同号双在线（PANTHEON_SID=1/7）与受控跨服只读演示\n"
        "SID 1 NovaOne & SID 7 NovaSeven dual-online + 1->7 read + 7->1 reject verified\n"
        "完成 · 多服同号双在线 SID 1/7 · 独立改名、重连冷读与 1→7 受控跨服只读核对通过\n"
        "MULTI_SID_OK 1 7\n"
    )

    def test_accepts_valid_multi_sid_output_and_checks_conflicts_env_and_bad_args(self):
        check.verify_multi_sid_demo_output(self.VALID_OUTPUT, "", 0)
        minimal = (
            "本地多服同号双在线（PANTHEON_SID=1/7）与受控跨服只读演示\n"
            "完成 · 多服同号双在线 SID 1/7 · 独立改名、重连冷读与 1→7 受控跨服只读核对通过\n"
            "MULTI_SID_OK 1 7\n"
        )
        check.verify_multi_sid_demo_output(minimal, "", 0)

        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            for name in ("roma-player", "lares-account", "janus-room"):
                (pkg / name).write_text("#!/bin/sh\n", encoding="utf-8")
            run_py = pkg / "run.py"
            run_py.write_text("", encoding="utf-8")
            launcher = [sys.executable, "-I", run_py]
            calls = []

            def fake_invoke(*args, timeout=None, input_text=None, extra_env=None):
                calls.append((args, input_text, extra_env))
                if list(args[:3]) == launcher and len(args) == 4 and args[3] == "--multi-sid":
                    return subprocess.CompletedProcess(args, 0, self.VALID_OUTPUT, "")
                if list(args[:3]) == launcher and len(args) > 4:
                    return subprocess.CompletedProcess(args, 2, "", "usage\n")
                return subprocess.CompletedProcess(args, 1, "", "invalid input\n")

            check.verify_multi_sid_demo(launcher, pkg, fake_invoke)
            # 15 conflicts + 1 happy + 3 bad lares args + 5 bad lares stdin + 1 bad lares env
            # + 5 bad janus args + 4 bad player args = 34
            self.assertEqual(len(calls), 34)
            env_calls = [c for c in calls if c[2] == {"PANTHEON_SID": "7"}]
            self.assertEqual(len(env_calls), 1)
            self.assertEqual(env_calls[0][0], (pkg / "lares-account", "--multi-sid"))

    def test_rejects_bad_multi_sid_output_missing_binaries_symlinks_env_and_leaks(self):
        lines = self.VALID_OUTPUT.splitlines()
        bad_outputs = (
            ("nonzero_exit", self.VALID_OUTPUT, "", 1),
            ("panic", self.VALID_OUTPUT, "panic: SECRET-BOOM\n", 0),
            ("traceback", self.VALID_OUTPUT, "Traceback (most recent call last):\n", 0),
            ("crlf", self.VALID_OUTPUT.replace("\n", "\r\n"), "", 0),
            ("missing_newline", self.VALID_OUTPUT[:-1], "", 0),
            ("missing_banner", "\n".join(lines[1:]) + "\n", "", 0),
            ("missing_done", "\n".join([lines[0], lines[1], lines[3]]) + "\n", "", 0),
            ("reversed_sids", self.VALID_OUTPUT.replace("MULTI_SID_OK 1 7", "MULTI_SID_OK 7 1"), "", 0),
            ("old_sid_marker", self.VALID_OUTPUT.replace("MULTI_SID_OK 1 7", "SID_OK 7"), "", 0),
            ("not_final", self.VALID_OUTPUT + "extra\n", "", 0),
            ("duplicate_ok", self.VALID_OUTPUT + "MULTI_SID_OK 1 7\n", "", 0),
            ("pseudo_suffix", "\n".join(lines[:-1] + ["MULTI_SID_OK 1 7 extra"]) + "\n", "", 0),
            ("leaked_login_token_stdout", lines[0] + "\nlogin_token=SECRET\n" + "\n".join(lines[2:]) + "\n", "", 0),
            ("leaked_reissued_token_stderr", self.VALID_OUTPUT, "reissued_token=SECRET\n", 0),
        )
        for name, out, err, code in bad_outputs:
            with self.subTest(case=name), self.assertRaises(check.CheckFailure) as ctx:
                check.verify_multi_sid_demo_output(out, err, code)
            self.assertNotIn("SECRET", str(ctx.exception))

        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            (pkg / "roma-player").write_text("#!/bin/sh\n", encoding="utf-8")
            (pkg / "janus-room").write_text("#!/bin/sh\n", encoding="utf-8")
            with self.assertRaises(check.CheckFailure):
                check.verify_multi_sid_demo([sys.executable, "-I", pkg / "run.py"], pkg, lambda *a, **kw: None)

            outside = pkg / "ext-account"
            outside.write_text("#!/bin/sh\n", encoding="utf-8")
            (pkg / "lares-account").symlink_to(outside)
            with self.assertRaises(check.CheckFailure):
                check.verify_multi_sid_demo([sys.executable, "-I", pkg / "run.py"], pkg, lambda *a, **kw: None)

        for case_name in ("echoing_stdin_sentinel", "accepting_forbidden_env", "accepting_bad_janus", "accepting_bad_player"):
            with self.subTest(case=case_name), tempfile.TemporaryDirectory() as tmp:
                pkg = Path(tmp)
                for name in ("roma-player", "lares-account", "janus-room"):
                    (pkg / name).write_text("#!/bin/sh\n", encoding="utf-8")
                run_py = pkg / "run.py"
                run_py.write_text("", encoding="utf-8")
                launcher = [sys.executable, "-I", run_py]

                def bad_invoke(*args, timeout=None, input_text=None, extra_env=None):
                    if list(args[:3]) == launcher and len(args) == 4 and args[3] == "--multi-sid":
                        return subprocess.CompletedProcess(args, 0, self.VALID_OUTPUT, "")
                    if list(args[:3]) == launcher and len(args) > 4:
                        return subprocess.CompletedProcess(args, 2, "", "usage\n")
                    if case_name == "echoing_stdin_sentinel" and args[0].name == "lares-account" and input_text and "r74badkeymarker1" in input_text:
                        return subprocess.CompletedProcess(args, 1, "", "bad key r74badkeymarker1\n")
                    if case_name == "accepting_forbidden_env" and args[0].name == "lares-account" and extra_env == {"PANTHEON_SID": "7"}:
                        return subprocess.CompletedProcess(args, 0, "ok\n", "")
                    if case_name == "accepting_bad_janus" and args[0].name == "janus-room":
                        return subprocess.CompletedProcess(args, 0, "MULTI_SID_OK 1 7\n", "")
                    if case_name == "accepting_bad_player" and args[0].name == "roma-player":
                        return subprocess.CompletedProcess(args, 0, "READY 127.0.0.1:1 b\n", "")
                    return subprocess.CompletedProcess(args, 1, "", "usage\n")

                with self.assertRaises(check.CheckFailure) as ctx:
                    check.verify_multi_sid_demo(launcher, pkg, bad_invoke)
                self.assertNotIn("r74badkeymarker1", str(ctx.exception))


if __name__ == "__main__":
    unittest.main()
