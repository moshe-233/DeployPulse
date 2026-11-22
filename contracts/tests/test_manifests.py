"""Cross-artifact coverage checks, not product-acceptance execution."""
import json
import pathlib
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[2]


def read(name):
    return json.loads((ROOT / "contracts" / name).read_text())


class Manifests(unittest.TestCase):
    def test_acceptance_has_each_required_subcase_with_observable_assertions(self):
        cases = read("acceptance.json")["scenarios"]
        expected = {"S1", "S2", "S3", "S4", "S5a", "S5b", "S6", "S7a", "S7b", "S7c", "S8a", "S8b",
                    "S9a", "S9b", "S9c", "S9d", "S9e", "S9f", "S10a", "S10b", "S10c", "S10d", "S10e",
                    "S10-dual-fail", "S11a", "S11b", "S12", "S13"}
        self.assertEqual({case["id"] for case in cases}, expected)
        self.assertEqual(len(cases), len(expected))
        for case in cases:
            with self.subTest(case=case["id"]):
                self.assertEqual(case["execution"], "not_executed")
                self.assertTrue(case["owner"] and case["injection_point"])
                self.assertGreaterEqual(len(case["assertions"]), 2)
                self.assertTrue(case["required_evidence"] and case["target_gate"])

    def test_matrix_complete_and_consistent_with_edges(self):
        lifecycle = read("lifecycle.json")
        expected_states = {"PENDING", "BUILDING", "PRECHECKING", "SWITCHING", "OBSERVING", "SUCCEEDED", "FAILED"}
        self.assertEqual(set(lifecycle["states"]), expected_states)
        matrix = lifecycle["matrix"]
        self.assertEqual(len(matrix), 49)
        pairs = {(item["from"], item["to"]) for item in matrix}
        self.assertEqual(pairs, {(source, target) for source in expected_states for target in expected_states})
        allowed = {(item["from"], item["to"]) for item in matrix if item["allowed"]}
        self.assertEqual(len(allowed), 10)
        self.assertEqual(allowed, {(edge["from_state"], edge["to_state"]) for edge in lifecycle["legal_edges"]})

    def test_cli_operations_resolve_and_future_write_sets_are_disjoint(self):
        api = read("openapi.json")
        operations = {op["operationId"] for path in api["paths"].values() for op in path.values()}
        commands = read("cli.json")["commands"]
        self.assertEqual(len(commands), 6)
        for command in commands:
            self.assertIn(command["operation_id"], operations)
        plan = read("implementation-order.json")
        tasks = {item["id"]: item for item in plan["tasks"]}
        parallel = [tasks[ident] for ident in plan["parallel_after_shared_freeze"]]
        for index, left in enumerate(parallel):
            for right in parallel[index + 1:]:
                left_roots = {path.split("/")[0:2][0] if path.startswith("demo-app/") else "/".join(path.split("/")[:2]) for path in left["write_set"]}
                right_roots = {path.split("/")[0:2][0] if path.startswith("demo-app/") else "/".join(path.split("/")[:2]) for path in right["write_set"]}
                self.assertFalse(left_roots & right_roots)


if __name__ == "__main__":
    unittest.main()
