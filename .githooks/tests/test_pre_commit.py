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
        shutil.copy2(HOOK, self.hooks / "pre-commit")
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
