import json
import re
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parents[3]
PROMETHEUS_CONFIG = ROOT / "deploy" / "prometheus" / "prometheus.yml"
ALERT_RULES = ROOT / "deploy" / "prometheus" / "rules" / "alerts.yml"
ALERTMANAGER_CONFIG = ROOT / "deploy" / "alertmanager" / "alertmanager.yml"
METRICS_CONTRACT = ROOT / "contracts" / "metrics.json"


def read_text(path):
    return path.read_text(encoding="utf-8")


class MonitoringConfigurationTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.prometheus = read_text(PROMETHEUS_CONFIG)
        cls.rules = read_text(ALERT_RULES)
        cls.alertmanager = read_text(ALERTMANAGER_CONFIG)
        cls.contract = json.loads(read_text(METRICS_CONTRACT))

    def test_prometheus_file_sd_and_direct_targets(self):
        self.assertIn("scrape_interval: 5s", self.prometheus)
        self.assertIn("evaluation_interval: 5s", self.prometheus)
        self.assertIn("job_name: deploypulse-business", self.prometheus)
        self.assertIn('metrics_path: /metrics', self.prometheus)
        self.assertIn("honor_labels: false", self.prometheus)
        self.assertIn('files: ["/etc/prometheus/targets/*.json"]', self.prometheus)
        self.assertIn("refresh_interval: 1s", self.prometheus)
        self.assertNotIn("docker.sock", self.prometheus)
        self.assertNotIn("nginx", self.prometheus.lower())
        self.assertNotIn("127.0.0.1:9080", self.prometheus)
        self.assertIn(
            "job_name: deploypulse-control-plane\n"
            "    metrics_path: /metrics\n"
            "    honor_labels: false\n"
            "    static_configs:\n"
            '      - targets: ["172.30.0.1:9081"]',
            self.prometheus,
        )
        self.assertIn('targets: ["alertmanager:9093"]', self.prometheus)

    def test_alert_expressions_and_for_are_exact_contract_values(self):
        rules = re.findall(
            r"(?m)^      - alert: (.+)\n        expr: (.+)\n        for: (.+)$",
            self.rules,
        )
        self.assertEqual(
            [tuple(rule[key] for key in ("name", "expr", "for"))
             for rule in self.contract["alert_rules"]],
            rules,
        )

    def test_alertmanager_webhook_and_grouping(self):
        for label in ("alertname", "service", "deploy_id", "version", "slot"):
            self.assertIn(f"- {label}", self.alertmanager)
        self.assertIn("group_wait: 5s", self.alertmanager)
        self.assertIn(
            "http://172.30.0.1:9081/webhook/alertmanager", self.alertmanager
        )
        self.assertIn("send_resolved: true", self.alertmanager)
        self.assertRegex(self.alertmanager, r"repeat_interval:\s*[1-9]\d*[smhd]")
        self.assertIn("P3-07", self.alertmanager)


if __name__ == "__main__":
    unittest.main()
