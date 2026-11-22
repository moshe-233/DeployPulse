import copy
import importlib.util
import json
import pathlib
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[2]
SPEC = importlib.util.spec_from_file_location("validate_contracts", ROOT / "scripts/validate_contracts.py")
MODULE = importlib.util.module_from_spec(SPEC)


class ConfigSemantics(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        SPEC.loader.exec_module(MODULE)
        cls.example = json.loads((ROOT / "config.example.yaml").read_text())

    def test_default_and_timing_boundary_rejections(self):
        self.assertEqual(MODULE.config_errors(self.example), [])
        mutations = [
            ("max_request_duration", "10s", "A1"),
            ("observe_duration", "50s", "B"),
            ("scrape_interval", "0s", "positive_duration"),
            ("cooldown", "999999999999999999999999h", "duration_overflow"),
        ]
        for field, value, rule in mutations:
            cfg = copy.deepcopy(self.example)
            cfg["timing"][field] = value
            with self.subTest(field=field):
                self.assertTrue(any(rule in error for error in MODULE.config_errors(cfg)))

    def test_probe_equality_and_duplicate_service_rejected(self):
        cfg = copy.deepcopy(self.example)
        cfg["services"][0]["probe"]["interval"] = "10s"
        self.assertTrue(any("probe_budget" in e for e in MODULE.config_errors(cfg)))
        cfg = copy.deepcopy(self.example)
        cfg["services"].append(copy.deepcopy(cfg["services"][0]))
        self.assertTrue(any("unique_service" in e for e in MODULE.config_errors(cfg)))
        cfg = copy.deepcopy(self.example)
        cfg["services"][0]["memory_swap_bytes"] = cfg["services"][0]["memory_bytes"] * 2
        self.assertEqual(MODULE.config_errors(cfg), [])

    def test_public_management_without_token_and_untrusted_webhook_source(self):
        cfg = copy.deepcopy(self.example)
        cfg["management"]["listen"] = "0.0.0.0:9080"
        self.assertTrue(any("management_token" in e for e in MODULE.config_errors(cfg)))
        cfg = copy.deepcopy(self.example)
        cfg["webhooks"]["allowed_cidrs"] = ["0.0.0.0/0"]
        self.assertTrue(any("private_webhook" in e for e in MODULE.config_errors(cfg)))

    def test_duration_normalization_does_not_rewrite_network_names(self):
        cfg = copy.deepcopy(self.example)
        cfg["docker"]["network"] = "0s"
        self.assertEqual(MODULE.config_errors(cfg), [])


if __name__ == "__main__":
    unittest.main()
