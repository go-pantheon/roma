"""Unit tests for safe template collection in build.py."""
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
import build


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


class StartupPackagingTests(unittest.TestCase):
    def test_startup_binary_manifest_and_checker_present(self):
        self.assertEqual(
            [name for _, _, name in build.STARTUP_BINARIES],
            ["player", "room", "settle", "broadcaster", "gate", "account", "notice"],
        )
        checker = build.HERE / build.STARTUP_CHECK_SOURCE
        self.assertTrue(checker.is_file())
        self.assertFalse(checker.is_symlink())


if __name__ == "__main__":
    unittest.main()
