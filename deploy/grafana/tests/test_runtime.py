import importlib.util
import json
import unittest
from pathlib import Path


GRAFANA_ROOT = Path(__file__).resolve().parents[1]
REPO_ROOT = GRAFANA_ROOT.parents[1]


class DashboardTests(unittest.TestCase):
    def test_provisioned_dashboard_uses_contract_queries_and_identity_filters(self):
        dashboard = json.loads(
            (GRAFANA_ROOT / "dashboards/deploypulse.json").read_text(encoding="utf-8")
        )
        identity = ("service", "deploy_id", "version", "slot")
        variables = {variable["name"]: variable for variable in dashboard["templating"]["list"]}
        self.assertEqual(set(variables), set(identity))
        self.assertTrue(all(variable["includeAll"] for variable in variables.values()))
        contract = json.loads((REPO_ROOT / "contracts/metrics.json").read_text(encoding="utf-8"))
        alert = contract["alert_rules"][0]["expr"]
        p99, _, increase = alert.partition(" > 1 and on(service,deploy_id,version,slot) ")
        increase = increase.removesuffix(" > 0")
        filters = "".join(f',{label}=~"${{{label}:regex}}"' for label in identity)
        expected = {
            p99.replace('route="/api/ping"', 'route="/api/ping"' + filters),
            increase.replace('route="/api/ping"', 'route="/api/ping"' + filters),
        }
        targets = [
            target for panel in dashboard["panels"] for target in panel["targets"]
        ]
        self.assertTrue(expected.issubset({target["expr"] for target in targets}))
        self.assertTrue(
            all(target["datasource"]["uid"] == "deploypulse-prometheus" for target in targets)
        )
        self.assertTrue(all("or vector(0)" not in target["expr"] for target in targets))

    def test_provisioning_binds_fixed_datasource_and_dashboard_directory(self):
        datasource = (
            GRAFANA_ROOT / "provisioning/datasources/prometheus.yml"
        ).read_text(encoding="utf-8")
        provider = (
            GRAFANA_ROOT / "provisioning/dashboards/default.yml"
        ).read_text(encoding="utf-8")
        self.assertIn("uid: deploypulse-prometheus", datasource)
        self.assertIn("url: http://prometheus:9090", datasource)
        self.assertIn("path: /var/lib/grafana/dashboards", provider)


class RuntimeComparisonTests(unittest.TestCase):
    def setUp(self):
        spec = importlib.util.spec_from_file_location(
            "grafana_verify_runtime", GRAFANA_ROOT / "verify-runtime.py"
        )
        self.verifier = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.verifier)
        self.labels = {
            "service": "demo",
            "deploy_id": "new",
            "version": "v2",
            "slot": "green",
        }

    def test_normalizes_nan_to_null_without_losing_labels_or_time(self):
        prometheus = {
            "status": "success",
            "data": {
                "resultType": "matrix",
                "result": [{"metric": self.labels, "values": [[5, "NaN"], [10, "2.5"]]}],
            },
        }
        grafana = {
            "results": {"A": {"status": 200, "frames": [{
                "schema": {"fields": [
                    {"name": "Time", "type": "time"},
                    {"name": "Value", "type": "number", "labels": self.labels},
                ]},
                "data": {"values": [[5000, 10000], [None, 2.5]]},
            }]}},
        }
        direct = self.verifier.prometheus_series(prometheus)
        frames = self.verifier.grafana_series(grafana)
        self.verifier.compare_series(direct, frames)
        self.assertEqual(next(iter(frames.values()))[5000], None)

    def test_zero_for_nan_is_rejected(self):
        with self.assertRaisesRegex(ValueError, "value"):
            self.verifier.compare_series({(): {5000: None}}, {(): {5000: 0.0}})

    def test_dropped_identity_is_rejected(self):
        with self.assertRaisesRegex(ValueError, "labels"):
            self.verifier.compare_series(
                {(("deploy_id", "new"),): {5000: 2.0}}, {(): {5000: 2.0}}
            )


if __name__ == "__main__":
    unittest.main()
