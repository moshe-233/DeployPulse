import importlib.util
import os
import stat
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch


MODULE_PATH = Path(__file__).resolve().parents[1] / "prepare-runtime.py"
MODULE_SPEC = importlib.util.spec_from_file_location("prepare_runtime", MODULE_PATH)
prepare_runtime = importlib.util.module_from_spec(MODULE_SPEC)
sys.modules[MODULE_SPEC.name] = prepare_runtime
MODULE_SPEC.loader.exec_module(prepare_runtime)


class RuntimePreparationTests(unittest.TestCase):
    def layout(self, root):
        return prepare_runtime.RuntimeLayout(
            project_root=Path(root),
            generated_dir=Path(root) / "deploy" / "generated",
            data_dir=Path(root) / "data",
        )

    def test_first_prepare_creates_runtime_directories_and_bootstrap_config(self):
        with tempfile.TemporaryDirectory() as root:
            layout = self.layout(root)
            source = layout.project_root / "deploy" / "nginx" / "bootstrap.conf"
            source.parent.mkdir(parents=True)
            source.write_text("bootstrap configuration\n", encoding="utf-8")

            prepare_runtime.prepare(layout)

            self.assertEqual(
                (layout.nginx_runtime_dir / "nginx.conf").read_text(encoding="utf-8"),
                "bootstrap configuration\n",
            )
            self.assertTrue(layout.nginx_runtime_dir.is_dir())
            self.assertTrue(layout.targets_dir.is_dir())
            self.assertEqual(
                stat.S_IMODE(layout.nginx_runtime_dir.stat().st_mode), 0o755
            )
            self.assertEqual(
                stat.S_IMODE(layout.targets_dir.stat().st_mode), 0o755
            )
            self.assertEqual(
                stat.S_IMODE(
                    (layout.nginx_runtime_dir / "nginx.conf").stat().st_mode
                ),
                0o644,
            )

    def test_second_prepare_preserves_live_config_and_targets(self):
        with tempfile.TemporaryDirectory() as root:
            layout = self.layout(root)
            source = layout.project_root / "deploy" / "nginx" / "bootstrap.conf"
            source.parent.mkdir(parents=True)
            source.write_text("bootstrap configuration\n", encoding="utf-8")
            prepare_runtime.prepare(layout)

            live_config = layout.nginx_runtime_dir / "nginx.conf"
            targets_file = layout.targets_dir / "demo.json"
            live_config.write_text("candidate configuration\n", encoding="utf-8")
            targets_file.write_text('{"targets":["172.30.0.1:9081"]}\n', encoding="utf-8")

            prepare_runtime.prepare(layout)

            self.assertEqual(
                live_config.read_text(encoding="utf-8"), "candidate configuration\n"
            )
            self.assertEqual(
                targets_file.read_text(encoding="utf-8"),
                '{"targets":["172.30.0.1:9081"]}\n',
            )

    def test_prepare_rejects_file_instead_of_runtime_directory(self):
        with tempfile.TemporaryDirectory() as root:
            layout = self.layout(root)
            source = layout.project_root / "deploy" / "nginx" / "bootstrap.conf"
            source.parent.mkdir(parents=True)
            source.write_text("bootstrap configuration\n", encoding="utf-8")
            layout.targets_dir.parent.mkdir(parents=True)
            layout.targets_dir.write_text("not a directory\n", encoding="utf-8")

            with self.assertRaises(prepare_runtime.RuntimePreparationError):
                prepare_runtime.prepare(layout)

    def test_prepare_rejects_unwritable_parent(self):
        with tempfile.TemporaryDirectory() as root:
            layout = self.layout(root)
            source = layout.project_root / "deploy" / "nginx" / "bootstrap.conf"
            source.parent.mkdir(parents=True)
            source.write_text("bootstrap configuration\n", encoding="utf-8")
            locked = Path(root) / "locked"
            locked.mkdir()
            os.chmod(locked, 0o555)
            layout.generated_dir = locked / "generated"
            layout.data_dir = locked / "data"

            try:
                with self.assertRaises(prepare_runtime.RuntimePreparationError):
                    prepare_runtime.prepare(layout)
            finally:
                os.chmod(locked, 0o755)

    def test_prepare_rejects_split_filesystems_before_seeding(self):
        with tempfile.TemporaryDirectory() as root:
            layout = self.layout(root)
            source = layout.bootstrap_source
            source.parent.mkdir(parents=True)
            source.write_text("bootstrap configuration\n", encoding="utf-8")
            original_stat = Path.stat

            def stat_path(path, *args, **kwargs):
                result = original_stat(path, *args, **kwargs)
                if path == layout.targets_dir:
                    return SimpleNamespace(
                        st_mode=result.st_mode, st_dev=result.st_dev + 1
                    )
                return result

            with patch.object(Path, "stat", stat_path):
                with self.assertRaisesRegex(
                    prepare_runtime.RuntimePreparationError, "filesystem"
                ):
                    prepare_runtime.prepare(layout)
            self.assertFalse((layout.nginx_runtime_dir / "nginx.conf").exists())

    def test_secret_rejects_empty_content(self):
        with tempfile.TemporaryDirectory() as root:
            path = Path(root) / "secret"
            path.write_text(" \n", encoding="utf-8")
            path.chmod(0o600)
            with self.assertRaisesRegex(
                prepare_runtime.RuntimePreparationError, "empty"
            ):
                prepare_runtime.validate_secret(path)

    def test_secret_owner_must_match_configured_grafana_uid(self):
        with tempfile.TemporaryDirectory() as root:
            path = Path(root) / "secret"
            path.write_text("password", encoding="utf-8")
            path.chmod(0o600)
            with self.assertRaisesRegex(
                prepare_runtime.RuntimePreparationError, "owner"
            ):
                prepare_runtime.validate_secret(path, path.stat().st_uid + 1)

    def test_bootstrap_has_an_independent_readiness_route(self):
        config = MODULE_PATH.with_name("bootstrap.conf").read_text(encoding="utf-8")
        self.assertRegex(config, r"location = /readyz\s*\{[^}]*return 200\b")
        self.assertRegex(config, r"location = /api/ping\s*\{[^}]*return 503\b")

    def test_shared_proxy_settings_do_not_expose_management(self):
        config = MODULE_PATH.with_name("proxy.conf").read_text(encoding="utf-8")
        self.assertNotIn("deploypulse_management", config)
        self.assertNotIn(":9080", config)


class NetworkVerificationTests(unittest.TestCase):
    def test_wrong_driver_is_rejected_even_with_matching_ipam(self):
        def runner(*args, **kwargs):
            return subprocess.CompletedProcess(
                args, 0,
                '[{"Driver":"overlay","IPAM":{"Config":'
                '[{"Subnet":"172.30.0.0/24","Gateway":"172.30.0.1"}]}}]',
                "",
            )

        with self.assertRaisesRegex(prepare_runtime.RuntimePreparationError, "driver"):
            prepare_runtime.verify_network(apply=True, runner=runner)

    def test_inspect_failure_is_not_treated_as_missing(self):
        def runner(command, **kwargs):
            self.assertEqual(command[2], "inspect")
            return subprocess.CompletedProcess(command, 1, "", "permission denied")

        with self.assertRaisesRegex(
            prepare_runtime.RuntimePreparationError, "permission denied"
        ):
            prepare_runtime.verify_network(apply=True, runner=runner)

    def test_missing_network_is_created_and_verified(self):
        actions = []

        def runner(command, **kwargs):
            actions.append(command[2])
            if len(actions) == 1:
                return subprocess.CompletedProcess(
                    command, 1, "[]",
                    "Error response from daemon: network deploypulse-net not found\n",
                )
            if command[2] == "create":
                return subprocess.CompletedProcess(command, 0, "created", "")
            return subprocess.CompletedProcess(
                command, 0,
                '[{"Driver":"bridge","IPAM":{"Config":'
                '[{"Subnet":"172.30.0.0/24","Gateway":"172.30.0.1"}]}}]',
                "",
            )

        prepare_runtime.verify_network(apply=True, runner=runner)
        self.assertEqual(actions, ["inspect", "create", "inspect"])


if __name__ == "__main__":
    unittest.main()
