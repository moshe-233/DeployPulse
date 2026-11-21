"""Exercise the real pre-commit hook in disposable, isolated Git repositories."""

import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


HOOK = Path(__file__).resolve().parents[1] / "pre-commit"


class PreCommitTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="deploypulse-hook-test-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.repo = self.root / "repo"
        self.repo.mkdir()
        self.env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
        self.env.update(GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull,
                        GIT_TERMINAL_PROMPT="0", LC_ALL="C")
        self.git("init", "-q", "-b", "main", "--template=")
        self.git("config", "user.name", "Hook Test")
        self.git("config", "user.email", "hook-test@example.invalid")
        self.git("config", "commit.gpgsign", "false")
        self.git("config", "core.quotePath", "true")
        for name in ("AGENTS.md", "docs/adr/0001.md",
                     "docs/verification/evidence.json", "internal/example.txt"):
            self.write(name, "baseline\n")
        self.git("add", ".")
        self.git("commit", "-qm", "baseline")
        self.hooks = self.root / "hooks"
        self.hooks.mkdir()
        for path in HOOK.parent.iterdir():
            if path.is_file():
                shutil.copy2(path, self.hooks / path.name)
        self.git("config", "core.hooksPath", str(self.hooks))

    def git(self, *args, check=True):
        return subprocess.run(["git", *args], cwd=self.repo, env=self.env,
                              text=True, capture_output=True, check=check)

    def write(self, name, text):
        path = self.repo / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)

    def ai_branch(self):
        self.git("switch", "-qc", "ai/review-test")

    def commit(self, blocked):
        self.git("add", "-A")
        before = self.git("rev-parse", "HEAD").stdout
        result = self.git("commit", "-qm", "exercise hook", check=False)
        if blocked:
            self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertIn("[BLOCKED]", result.stderr)
            self.assertEqual(self.git("rev-parse", "HEAD").stdout, before)
        else:
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_ai_protected_edit_blocked(self):
        self.ai_branch()
        self.write("AGENTS.md", "changed\n")
        self.commit(blocked=True)

    def test_ai_branch_with_same_named_tag_still_blocked(self):
        self.ai_branch()
        self.git("tag", "ai/review-test")
        self.write("AGENTS.md", "changed\n")
        self.commit(blocked=True)

    def test_ai_protected_rename_out_blocked(self):
        self.ai_branch()
        self.git("mv", "docs/adr/0001.md", "docs/moved-adr.md")
        self.commit(blocked=True)

    def test_ai_rename_into_protected_path_blocked(self):
        self.ai_branch()
        (self.repo / "docs/spec").mkdir()
        self.git("mv", "internal/example.txt", "docs/spec/contract.md")
        self.commit(blocked=True)

    def test_ai_unicode_protected_path_blocked(self):
        self.ai_branch()
        self.write("docs/spec/规格.md", "contract\n")
        self.commit(blocked=True)

    def test_ai_newline_protected_path_blocked(self):
        self.ai_branch()
        self.write("docs/spec/line\nbreak.md", "contract\n")
        self.commit(blocked=True)

    def test_ai_new_evidence_blocked(self):
        self.ai_branch()
        self.write("docs/verification/new.json", "{}\n")
        self.commit(blocked=True)

    def test_ai_normal_source_change_allowed(self):
        self.ai_branch()
        self.write("internal/example.txt", "source change\n")
        self.commit(blocked=False)

    def test_ai_similarly_named_file_allowed(self):
        self.ai_branch()
        self.write("AGENTS.md.example", "not a control file\n")
        self.commit(blocked=False)

    def test_shared_contract_paths_blocked(self):
        self.ai_branch()
        paths = (
            "go.mod", "go.sum", "internal/domain/types.go",
            "internal/api/contracts.go", "internal/config/contracts.go",
            "internal/config/contracts_test.go", "internal/api/http_contract_test.go",
            "internal/store/migrations/0001_initial.sql", "contracts/openapi.json",
            "contracts/tests/test_schemas.py", "config.example.yaml",
            "internal/wire/types.gen.go", "scripts/generate_wire.py",
            "scripts/validate_contracts.py",
        )
        for path in paths:
            with self.subTest(path=path):
                self.write(path, "candidate contract\n")
                self.commit(blocked=True)
                # Remove only this disposable fixture before testing the next path.
                self.git("rm", "-f", "--", path)

    def test_contract_changes_blocked_including_rename_and_type(self):
        path = "internal/config/contracts.go"
        self.write(path, "frozen\n")
        self.commit(blocked=False)
        self.ai_branch()
        target = self.repo / path
        self.write(path, "changed\n")
        self.commit(blocked=True)
        target.unlink()
        self.commit(blocked=True)
        target.symlink_to("../example.txt")
        self.commit(blocked=True)
        target.unlink()
        self.write(path, "frozen\n")
        self.git("add", path)
        self.git("mv", path, "internal/config/renamed.go")
        self.commit(blocked=True)

    def test_contract_rename_in_blocked(self):
        self.ai_branch()
        (self.repo / "internal/api").mkdir()
        self.git("mv", "internal/example.txt", "internal/api/contracts.go")
        self.commit(blocked=True)

    def test_stage_two_has_no_contract_exemption(self):
        self.git("switch", "-qc", "ai/stage2-contracts")
        self.write("go.mod", "module example.invalid/test\n")
        self.commit(blocked=True)

    def test_other_branch_prefix_has_no_exemption(self):
        self.git("switch", "-qc", "feature/test")
        self.write("AGENTS.md", "changed\n")
        self.commit(blocked=True)

    def test_detached_contract_change_blocked(self):
        self.git("switch", "--detach", "-q")
        self.write("internal/config/contracts.go", "changed\n")
        self.commit(blocked=True)

    def test_config_implementation_and_ordinary_tests_allowed(self):
        self.ai_branch()
        self.write("internal/config/loader.go", "implementation\n")
        self.write("internal/config/loader_test.go", "ordinary tests\n")
        self.commit(blocked=False)

    def test_main_contract_commit_allowed(self):
        self.write("internal/config/contracts.go", "human reviewed contract\n")
        self.commit(blocked=False)

    def test_missing_protection_list_fails_closed(self):
        (self.hooks / "protected-paths").unlink(missing_ok=True)
        self.ai_branch()
        self.write("internal/example.txt", "change\n")
        self.commit(blocked=True)

    def prepare_legacy_contract_branch(self):
        # Simulate commits made before contract protection existed, without bypass flags.
        base = self.git("rev-parse", "HEAD").stdout.strip()
        self.write("internal/config/contracts.go", "legacy candidate\n")
        self.commit(blocked=False)
        self.git("branch", "-m", "main", "ai/legacy")
        self.write("internal/legacy.txt", "ordinary latest commit\n")
        self.commit(blocked=False)
        self.git("switch", "-qc", "main", base)
        self.write("internal/main.txt", "main implementation\n")
        self.commit(blocked=False)

    def test_main_automatic_merge_cannot_import_contracts(self):
        self.prepare_legacy_contract_branch()
        before = self.git("rev-parse", "HEAD").stdout
        result = self.git("merge", "--no-ff", "-m", "merge legacy", "ai/legacy", check=False)
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("[BLOCKED]", result.stderr)
        self.assertEqual(self.git("rev-parse", "HEAD").stdout, before)

    def test_main_manual_merge_cannot_import_contracts(self):
        self.prepare_legacy_contract_branch()
        self.git("merge", "--no-ff", "--no-commit", "ai/legacy")
        self.commit(blocked=True)

    def test_main_ordinary_merge_allowed(self):
        self.ai_branch()
        self.write("internal/example.txt", "implementation\n")
        self.commit(blocked=False)
        self.git("switch", "-q", "main")
        self.git("merge", "--no-ff", "-m", "merge implementation", "ai/review-test")

    def test_integration_check_rejects_staged_contract_on_main(self):
        self.write("internal/config/contracts.go", "unapproved candidate\n")
        self.git("add", "-A")
        result = subprocess.run([str(self.hooks / "pre-commit"), "--check-integration"],
                                cwd=self.repo, env=self.env, text=True, capture_output=True)
        self.assertNotEqual(result.returncode, 0, result.stderr)
        self.assertIn("[BLOCKED]", result.stderr)

    def test_rebase_onto_approved_main_preserves_contract(self):
        self.ai_branch()
        self.write("internal/example.txt", "implementation\n")
        self.commit(blocked=False)
        self.git("switch", "-q", "main")
        self.write("internal/config/contracts.go", "approved contract\n")
        self.commit(blocked=False)
        self.git("switch", "-q", "ai/review-test")
        self.git("rebase", "main")
        self.assertEqual(self.git("show", "HEAD:internal/config/contracts.go").stdout,
                         "approved contract\n")
        self.assertEqual(self.git("diff", "main", "--", "internal/config/contracts.go").stdout, "")

    def test_main_control_edit_allowed(self):
        self.write("AGENTS.md", "human reviewed update\n")
        self.commit(blocked=False)

    def test_main_new_evidence_allowed(self):
        self.write("docs/verification/新证据.json", "{}\n")
        self.commit(blocked=False)

    def test_main_evidence_edit_blocked(self):
        self.write("docs/verification/evidence.json", "changed\n")
        self.commit(blocked=True)

    def test_main_evidence_delete_blocked(self):
        (self.repo / "docs/verification/evidence.json").unlink()
        self.commit(blocked=True)

    def test_main_evidence_rename_out_blocked(self):
        self.git("mv", "docs/verification/evidence.json", "docs/moved.json")
        self.commit(blocked=True)

    def test_main_evidence_type_change_blocked(self):
        path = self.repo / "docs/verification/evidence.json"
        path.unlink()
        path.symlink_to("../adr/0001.md")
        self.commit(blocked=True)

    def test_detached_evidence_edit_blocked(self):
        self.git("switch", "--detach", "-q")
        self.write("docs/verification/evidence.json", "changed\n")
        self.commit(blocked=True)

    def test_unstaged_protected_edit_is_not_committed(self):
        self.ai_branch()
        self.write("internal/example.txt", "source change\n")
        self.git("add", "internal/example.txt")
        self.write("AGENTS.md", "unstaged user work\n")
        result = self.git("commit", "-qm", "source only", check=False)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.git("show", "HEAD:AGENTS.md").stdout, "baseline\n")
        self.assertEqual((self.repo / "AGENTS.md").read_text(), "unstaged user work\n")

    def test_corrupt_index_fails_closed(self):
        self.ai_branch()
        (self.repo / ".git/index").write_bytes(b"not a git index")
        result = subprocess.run([str(self.hooks / "pre-commit")], cwd=self.repo,
                                env=self.env, text=True, capture_output=True)
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)


if __name__ == "__main__":
    unittest.main()
