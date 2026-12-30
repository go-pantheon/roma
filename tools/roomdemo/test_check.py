"""Unit tests for black-box verification helpers in check.py."""
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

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
    def test_accepts_standalone_delivery_ok(self):
        for stdout in (
            "DELIVERY_OK\n",
            "login deferred\ntick delivered\nDELIVERY_OK\n",
            "step 1\nDELIVERY_OK\nsummary\n",
        ):
            with self.subTest(stdout=stdout):
                check.verify_player_delivery_output(stdout, "", 0)

    def test_rejects_bad_delivery_output(self):
        cases = (
            ("nonzero_exit", "DELIVERY_OK\n", "", 1),
            ("panic_in_stderr", "DELIVERY_OK\n", "panic: boom\n", 0),
            ("empty_stdout", "", "", 0),
            ("missing_newline", "DELIVERY_OK", "", 0),
            ("crlf", "DELIVERY_OK\r\n", "", 0),
            ("missing_marker", "step 1\nstep 2\n", "", 0),
            ("substring_prefix", "PRE_DELIVERY_OK\n", "", 0),
            ("substring_suffix", "DELIVERY_OK_EXTRA\n", "", 0),
            ("duplicate_marker", "DELIVERY_OK\nDELIVERY_OK\n", "", 0),
        )
        for name, stdout, stderr, code in cases:
            with self.subTest(case=name), self.assertRaises(RuntimeError):
                check.verify_player_delivery_output(stdout, stderr, code)

    def test_verify_player_delivery_invokes_only_flag_with_tick_budget_and_rejects_extra_args(self):
        calls = []

        def fake_invoke(*args, timeout=None):
            calls.append((args, timeout))
            if len(args) == 2 and args[1] == "--delivery":
                return subprocess.CompletedProcess(args, 0, "step\nDELIVERY_OK\n", "")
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
            with self.assertRaises(RuntimeError):
                check.verify_player_delivery(missing, lambda *a, **kw: None)

            binary = Path(tmp) / "roma-player"
            binary.write_text("#!/bin/sh\n", encoding="utf-8")
            bad_extra_results = (
                ("exit_zero", subprocess.CompletedProcess((), 0, "", "usage\n")),
                ("stdout_present", subprocess.CompletedProcess((), 1, "DELIVERY_OK\n", "usage\n")),
                ("empty_stderr", subprocess.CompletedProcess((), 1, "", "")),
                ("panic_stderr", subprocess.CompletedProcess((), 1, "", "panic: bad\n")),
            )
            for name, bad_res in bad_extra_results:
                def fake_invoke(*args, timeout=None, res=bad_res):
                    if len(args) == 2:
                        return subprocess.CompletedProcess(args, 0, "DELIVERY_OK\n", "")
                    return res

                with self.subTest(case=name), self.assertRaises(RuntimeError):
                    check.verify_player_delivery(binary, fake_invoke)


class VerifyGateDownlinkTests(unittest.TestCase):
    def test_accepts_final_standalone_downlink_ok(self):
        for stdout in (
            "DOWNLINK_OK\n",
            "dual gateway delivered\npartial verified\nDOWNLINK_OK\n",
        ):
            with self.subTest(stdout=stdout):
                check.verify_gate_downlink_output(stdout, "", 0)

    def test_rejects_bad_downlink_output(self):
        cases = (
            ("nonzero_exit", "DOWNLINK_OK\n", "", 1),
            ("panic_in_stderr", "DOWNLINK_OK\n", "panic: boom\n", 0),
            ("empty_stdout", "", "", 0),
            ("missing_newline", "DOWNLINK_OK", "", 0),
            ("crlf", "DOWNLINK_OK\r\n", "", 0),
            ("missing_marker", "step 1\nstep 2\n", "", 0),
            ("not_final_line", "DOWNLINK_OK\nextra\n", "", 0),
            ("substring_prefix", "PRE_DOWNLINK_OK\n", "", 0),
            ("substring_suffix", "DOWNLINK_OK_EXTRA\n", "", 0),
            ("duplicate_marker", "DOWNLINK_OK\nDOWNLINK_OK\n", "", 0),
        )
        for name, stdout, stderr, code in cases:
            with self.subTest(case=name), self.assertRaises(RuntimeError):
                check.verify_gate_downlink_output(stdout, stderr, code)

    def test_verify_gate_downlink_invokes_expected_commands_and_rejects_bad_args(self):
        calls = []

        def fake_invoke(*args, timeout=None):
            calls.append((args, timeout))
            if len(args) == 2 and args[1] == "--downlink" and args[0].name == "janus-room":
                return subprocess.CompletedProcess(args, 0, "step\nDOWNLINK_OK\n", "")
            return subprocess.CompletedProcess(args, 1, "", "usage error\n")

        with tempfile.TemporaryDirectory() as tmp:
            janus = Path(tmp) / "janus-room"
            broadcaster = Path(tmp) / "roma-broadcast"
            janus.write_text("#!/bin/sh\n", encoding="utf-8")
            broadcaster.write_text("#!/bin/sh\n", encoding="utf-8")
            check.verify_gate_downlink(janus, broadcaster, fake_invoke)

        self.assertEqual(len(calls), 10)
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
                ("janus_extra_empty_stderr", "janus-room", subprocess.CompletedProcess((), 1, "", "")),
                ("janus_extra_panic", "janus-room", subprocess.CompletedProcess((), 1, "", "panic: bad\n")),
                ("broadcast_exit_zero", "roma-broadcast", subprocess.CompletedProcess((), 0, "", "usage\n")),
                ("broadcast_stdout_sent", "roma-broadcast", subprocess.CompletedProcess((), 1, "DOWNLINK_SENT\n", "usage\n")),
                ("broadcast_stdout_partial", "roma-broadcast", subprocess.CompletedProcess((), 1, "DOWNLINK_PARTIAL\n", "usage\n")),
                ("broadcast_empty_stderr", "roma-broadcast", subprocess.CompletedProcess((), 1, "", "")),
                ("broadcast_panic", "roma-broadcast", subprocess.CompletedProcess((), 1, "", "panic: bad\n")),
            )
            for name, fail_bin, bad_res in bad_cases:
                def fake_invoke(*args, timeout=None, target=fail_bin, res=bad_res):
                    if len(args) == 2 and args[1] == "--downlink" and args[0].name == "janus-room":
                        return subprocess.CompletedProcess(args, 0, "DOWNLINK_OK\n", "")
                    if args[0].name == target:
                        return res
                    return subprocess.CompletedProcess(args, 1, "", "usage\n")

                with self.subTest(case=name), self.assertRaises(RuntimeError):
                    check.verify_gate_downlink(janus, broadcaster, fake_invoke)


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

        # 10 conflict checks + 1 happy run + 7 bad janus args + 4 bad roma args = 22
        self.assertEqual(len(calls), 22)
        happy = calls[10]
        self.assertEqual(happy[0], (*launcher, "--guild"))
        self.assertGreaterEqual(happy[1], 180)
        self.assertEqual(calls[11][0], (janus, "--guild"))
        self.assertEqual(calls[18][0], (roma, "--guild", "--unexpected"))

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


if __name__ == "__main__":
    unittest.main()
