"""Schema consumer tests; no HTTP/config/report runtime implementation is claimed."""
import copy
import json
import pathlib
import unittest

import jsonschema
from openapi_spec_validator import validate

ROOT = pathlib.Path(__file__).resolve().parents[2]


def read(name):
    return json.loads((ROOT / name).read_text())


class Schemas(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.api = read("contracts/openapi.json")

    def test_openapi_valid_and_all_refs_resolve(self):
        validate(self.api, base_uri=(ROOT / "contracts/openapi.json").as_uri())

    def test_prometheus_host_metrics_use_private_reachable_listener(self):
        # A loopback-only management listener is unreachable from Compose.
        operation = self.api["paths"]["/metrics"]["get"]
        servers = operation.get("servers", self.api["servers"])
        from urllib.parse import urlsplit
        import ipaddress
        addresses = [ipaddress.ip_address(urlsplit(server["url"]).hostname) for server in servers]
        self.assertTrue(addresses)
        self.assertTrue(all(address.is_private and not address.is_loopback and not address.is_unspecified
                            for address in addresses))

    def test_deploy_rejects_request_build_paths_and_injection(self):
        schema = {"$ref": "#/components/schemas/DeployRequest", "components": self.api["components"]}
        validator = jsonschema.Draft202012Validator(schema)
        validator.validate({"version": "v1.2.3", "fault_mode": "none"})
        for payload in ({"version": "../../etc"}, {"version": "v1;id"},
                        {"version": "$(whoami)"}, {"version": ""},
                        {"version": "v1", "context_dir": "/etc"},
                        {"version": "v1", "dockerfile": "evil"},
                        {"version": "v1", "fault_mode": "shell"}):
            with self.subTest(payload=payload), self.assertRaises(jsonschema.ValidationError):
                validator.validate(payload)

    def test_report_unavailable_never_contains_fake_numeric_zero(self):
        schema = read("contracts/report.schema.json")
        validator = jsonschema.Draft202012Validator(schema, format_checker=jsonschema.FormatChecker())
        report = read("contracts/examples/report-unavailable.json")
        validator.validate(report)
        mutated = copy.deepcopy(report)
        mutated["samples"]["frames"][0]["fd_count"]["value"] = 0
        with self.assertRaises(jsonschema.ValidationError):
            validator.validate(mutated)
        mutated = copy.deepcopy(report)
        mutated["traffic"]["p99_seconds"] = 0
        with self.assertRaises(jsonschema.ValidationError):
            validator.validate(mutated)
        mutated = copy.deepcopy(report)
        mutated["samples"]["frames"][0]["fd_count"]["unavailable_reason"] = ""
        with self.assertRaises(jsonschema.ValidationError):
            validator.validate(mutated)

    def test_report_zero_frames_and_inspect_unavailable_are_representable(self):
        validator = jsonschema.Draft202012Validator(read("contracts/report.schema.json"), format_checker=jsonschema.FormatChecker())
        validator.validate(read("contracts/examples/report-instant-exit.json"))

    def test_report_records_memory_limit_and_distinguishes_unlimited(self):
        validator = jsonschema.Draft202012Validator(read("contracts/report.schema.json"))
        report = read("contracts/examples/report-unavailable.json")
        # A report without memory.max loses the cgroup limit, so memory.current
        # cannot be interpreted relative to the OOM boundary.
        report["samples"]["frames"][0].pop("memory_limit", None)
        with self.assertRaises(jsonschema.ValidationError):
            validator.validate(report)
        report["samples"]["frames"][0]["memory_limit"] = {"status": "available", "value": {"unlimited": True}}
        validator.validate(report)
        report["samples"]["frames"][0]["memory_limit"] = {"status": "unavailable", "unavailable_reason": "cgroup_path_removed"}
        validator.validate(report)

    def test_delayed_event_and_unavailable_logs_remain_distinct(self):
        report = read("contracts/examples/report-delayed-alert.json")
        jsonschema.Draft202012Validator(read("contracts/report.schema.json"),
            format_checker=jsonschema.FormatChecker()).validate(report)
        self.assertLess(report["event_started_at"], report["event_received_at"])
        self.assertEqual(report["logs"]["status"], "unavailable")
        self.assertEqual(report["logs"]["unavailable_reason"], "docker_logs_read_failed")
        self.assertNotIn("value", report["logs"])

    def test_all_schema_definitions_and_example_config(self):
        for path in sorted((ROOT / "contracts").glob("*.schema.json")):
            with self.subTest(schema=path.name):
                jsonschema.Draft202012Validator.check_schema(json.loads(path.read_text()))
        schema = read("contracts/config.schema.json")
        example = read("config.example.yaml") # JSON syntax is a portable subset of YAML 1.2.
        jsonschema.Draft202012Validator(schema).validate(example)
        bad = copy.deepcopy(example)
        bad["storage"]["busy_timeout_ms"] = 4999
        with self.assertRaises(jsonschema.ValidationError):
            jsonschema.validate(bad, schema)
        bad = copy.deepcopy(example)
        bad["services"][0]["dockerfile"] = "../secret"
        with self.assertRaises(jsonschema.ValidationError):
            jsonschema.validate(bad, schema)

    def test_file_sd_requires_identity_and_real_container_address(self):
        schema = read("contracts/file-sd.schema.json")
        good = [{"targets": ["172.30.0.3:8080"], "labels": {
            "service": "demo", "deploy_id": "d_" + "1" * 32, "version": "v1", "slot": "green"}}]
        jsonschema.validate(good, schema)
        bad = copy.deepcopy(good)
        del bad[0]["labels"]["deploy_id"]
        with self.assertRaises(jsonschema.ValidationError):
            jsonschema.validate(bad, schema)


if __name__ == "__main__":
    unittest.main()
