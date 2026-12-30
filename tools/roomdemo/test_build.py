"""Unit tests for safe template collection in build.py."""
import ast
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
import build
import check


def _init_fake_lares(root: Path):
    subprocess.run(["git", "init", "-q", str(root)], check=True)
    tmpl = root / "app" / "account" / "configs.tmpl"
    tmpl.mkdir(parents=True)
    (root / "app" / "account" / "README.md").write_text(
        "# Account\nhealth 8000, HTTP 8100, gRPC 9100\n",
        encoding="utf-8",
    )
    (tmpl / "config.yaml").write_text(
        'server:\n  health: 0.0.0.0:8000\n  http:\n    addr: "${POD_IP}:8100"\n  grpc:\n    addr: "${POD_IP}:9100"\n'
        'data:\n  postgresql:\n    source: ${POSTGRES_SOURCE}\n  redis:\n    password: ${REDIS_PASSWORD}\n'
        'platform:\n  apple:\n    secret: "${APPLE_SECRET:}"\n',
        encoding="utf-8",
    )
    (tmpl / "registry.yaml").write_text(
        "etcd:\n  endpoints:\n    - etcd:2379\n  password: ${ETCD_PASSWORD}\n",
        encoding="utf-8",
    )
    (tmpl / "secret.yaml").write_text(
        "token_key: ${TOKEN_KEY}\nsession_key: ${SESSION_KEY}\nplatform_key: ${PLATFORM_KEY}\n",
        encoding="utf-8",
    )
    subprocess.run(
        ["git", "-C", str(root), "add", "app/account/README.md", "app/account/configs.tmpl"],
        check=True,
    )


class CollectTrackedAccountFilesTests(unittest.TestCase):
    def test_accepts_tracked_safe_templates_and_ignores_untracked_configs(self):
        with tempfile.TemporaryDirectory() as tmp:
            lares = Path(tmp)
            _init_fake_lares(lares)
            # Untracked local configs/ directory must never be packaged or break collection.
            local_cfg = lares / "app" / "account" / "configs"
            local_cfg.mkdir()
            (local_cfg / "secret.yaml").write_text("token_key: real-local-secret\n", encoding="utf-8")

            files = build.collect_tracked_account_files(lares)
            self.assertEqual(
                [rel for rel, _ in files],
                [
                    "app/account/README.md",
                    "app/account/configs.tmpl/config.yaml",
                    "app/account/configs.tmpl/registry.yaml",
                    "app/account/configs.tmpl/secret.yaml",
                ],
            )

    def test_rejects_untracked_extra_or_secret_template_files(self):
        with tempfile.TemporaryDirectory() as tmp:
            lares = Path(tmp)
            _init_fake_lares(lares)
            (lares / "app" / "account" / "configs.tmpl" / "secret.yaml").write_text(
                "token_key: " + ("a" * 32) + "\nsession_key: ${SESSION_KEY}\nplatform_key: ${PLATFORM_KEY}\n",
                encoding="utf-8",
            )
            with self.assertRaises(ValueError):
                build.collect_tracked_account_files(lares)

        with tempfile.TemporaryDirectory() as tmp:
            lares = Path(tmp)
            _init_fake_lares(lares)
            extra = lares / "app" / "account" / "configs.tmpl" / "extra.yaml"
            extra.write_text("x: 1\n", encoding="utf-8")
            subprocess.run(["git", "-C", str(lares), "add", str(extra)], check=True)
            with self.assertRaises(ValueError):
                build.collect_tracked_account_files(lares)

        with tempfile.TemporaryDirectory() as tmp:
            lares = Path(tmp)
            _init_fake_lares(lares)
            subprocess.run(
                ["git", "-C", str(lares), "rm", "-q", "--cached", "app/account/configs.tmpl/secret.yaml"],
                check=True,
            )
            with self.assertRaises(ValueError):
                build.collect_tracked_account_files(lares)


class RootPackagingTests(unittest.TestCase):
    def test_root_manifest_bundles_self_contained_check_py(self):
        self.assertEqual(
            build.ROOT_FILES,
            (
                "run.py",
                "check.py",
                "README.md",
                "SERVICES.md",
                "service.example.json",
                "gateway.example.json",
            ),
        )
        checker = build.HERE / "check.py"
        self.assertTrue(checker.is_file())
        self.assertFalse(checker.is_symlink())
        self.assertEqual(tuple(sorted(build.CONTRACT_FILES)), check._CONTRACT_FILES)

        tree = ast.parse(checker.read_text(encoding="utf-8"), filename=str(checker))
        for node in ast.walk(tree):
            if isinstance(node, ast.Import):
                for alias in node.names:
                    top = alias.name.split(".", 1)[0]
                    self.assertIn(top, sys.stdlib_module_names, f"non-stdlib import {alias.name}")
            elif isinstance(node, ast.ImportFrom):
                self.assertEqual(node.level, 0, f"relative import forbidden in check.py: {node.module}")
                if node.module:
                    top = node.module.split(".", 1)[0]
                    self.assertIn(top, sys.stdlib_module_names, f"non-stdlib import {node.module}")


class StartupPackagingTests(unittest.TestCase):
    def test_demo_binary_manifest_includes_lares_account_and_expected_targets(self):
        self.assertEqual(
            build.DEMO_BINARIES,
            (
                ("roma", "./app/room/cmd/roomdemo", "roma-room"),
                ("janus", "./app/gate/cmd/roomdemo", "janus-room"),
                ("janus", "./app/gate/cmd/registration", "janus-registration"),
                ("roma", "./app/player/cmd/playerdemo", "roma-player"),
                ("janus", "./app/gate/cmd/playerdemo", "janus-player"),
                ("roma", "./app/broadcaster/cmd/broadcastdemo", "roma-broadcast"),
                ("roma", "./tools/roomdemo/service", "roma-service"),
                ("roma", "./cmd/romaregistry", "roma-registry"),
                ("lares", "./app/account/cmd/accountdemo", "lares-account"),
                ("lares", "./app/notice/cmd/noticedemo", "lares-notice"),
                ("lares", "./app/notice/cmd/noticeschema", "lares-notice-schema"),
                ("lares", "./cmd/laresregistry", "lares-registry"),
            ),
        )
        names = [name for _, _, name in build.DEMO_BINARIES]
        self.assertEqual(len(names), len(set(names)))
        self.assertTrue(all(repo in ("roma", "janus", "lares") for repo, _, _ in build.DEMO_BINARIES))

    def test_startup_binary_manifest_and_checker_present(self):
        self.assertEqual(
            [name for _, _, name in build.STARTUP_BINARIES],
            ["player", "room", "settle", "broadcaster", "gate", "account", "notice", "mercury"],
        )
        checker = build.HERE / build.STARTUP_CHECK_SOURCE
        self.assertTrue(checker.is_file())
        self.assertFalse(checker.is_symlink())


class ContractPackagingTests(unittest.TestCase):
    def _make_api_client(self, root: Path):
        files = {
            "packet/packet.proto": 'syntax = "proto3";\n',
            "module/modules.proto": 'syntax = "proto3";\n',
            "sequence/announcement.proto": 'syntax = "proto3";\n',
            "sequence/guild.proto": 'syntax = "proto3";\n',
            "docs/client-frames.md": "# Client Frames\n",
            "docs/client-frames.json": (
                '{"version":1,"frames":['
                '{"name":"notice_1","kind":"notice","valid":true,"packet_hex":"080710012a026131","data_hex":"6131"},'
                '{"name":"notice_2","kind":"notice","valid":true,"packet_hex":"080710012a026132","data_hex":"6132"}'
                ']}\n'
            ),
        }
        for rel, content in files.items():
            p = root / rel
            p.parent.mkdir(parents=True, exist_ok=True)
            p.write_text(content, encoding="utf-8")

    def test_writes_contract_tree_and_sha256sums(self):
        with tempfile.TemporaryDirectory() as tmp:
            src = Path(tmp) / "api-client"
            out = Path(tmp) / "contract"
            self._make_api_client(src)
            build.write_contract_bundle(src, out)

            for rel in build.CONTRACT_FILES:
                self.assertTrue((out / rel).is_file(), rel)
            sums = (out / "SHA256SUMS").read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(sums), len(build.CONTRACT_FILES))
            self.assertEqual([line.split("  ", 1)[1] for line in sums], sorted(build.CONTRACT_FILES))

    def test_rejects_missing_or_invalid_contract(self):
        with tempfile.TemporaryDirectory() as tmp:
            src = Path(tmp) / "api-client"
            self._make_api_client(src)
            (src / "docs/client-frames.md").unlink()
            with self.assertRaises(FileNotFoundError):
                build.collect_contract_files(src)

        bad_payloads = (
            '{"version":1,"frames":[{"name":"only_one","kind":"notice","valid":true,"packet_hex":"aa","data_hex":""}]}\n',
            '{"version":true,"frames":['
            '{"name":"n1","kind":"notice","valid":true,"packet_hex":"aa","data_hex":""},'
            '{"name":"n2","kind":"notice","valid":true,"packet_hex":"bb","data_hex":""}]}\n',
            '{"version":1,"extra":1,"frames":['
            '{"name":"n1","kind":"notice","valid":true,"packet_hex":"aa","data_hex":""},'
            '{"name":"n2","kind":"notice","valid":true,"packet_hex":"bb","data_hex":""}]}\n',
            '{"version":1,"version":1,"frames":['
            '{"name":"n1","kind":"notice","valid":true,"packet_hex":"aa","data_hex":""},'
            '{"name":"n2","kind":"notice","valid":true,"packet_hex":"bb","data_hex":""}]}\n',
            '{"version":1,"frames":['
            '{"name":"n1","name":"n1b","kind":"notice","valid":true,"packet_hex":"aa","data_hex":""},'
            '{"name":"n2","kind":"notice","valid":true,"packet_hex":"bb","data_hex":""}]}\n',
        )
        for bad_json in bad_payloads:
            with self.subTest(bad_json=bad_json), tempfile.TemporaryDirectory() as tmp:
                src = Path(tmp) / "api-client"
                self._make_api_client(src)
                (src / "docs/client-frames.json").write_text(bad_json, encoding="utf-8")
                with self.assertRaises(ValueError):
                    build.collect_contract_files(src)


if __name__ == "__main__":
    unittest.main()
