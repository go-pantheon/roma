"""Unit tests for closed-set admin --verbose stderr verification in check.py."""
from pathlib import Path
import sys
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


if __name__ == "__main__":
    unittest.main()
