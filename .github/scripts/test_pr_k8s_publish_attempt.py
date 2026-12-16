#!/usr/bin/env python3
"""Exercise the CI rerun guard without contacting GitHub."""

from __future__ import annotations

import os
from pathlib import Path
import subprocess
import tempfile
import unittest


HELPER = Path(__file__).with_name("verify_pr_k8s_publish_attempt.sh")


class VerifyInitialK8sPublishAttemptTest(unittest.TestCase):
    def setUp(self) -> None:
        self.temp_dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp_dir.cleanup)
        self.root = Path(self.temp_dir.name)
        self.bin_dir = self.root / "bin"
        self.bin_dir.mkdir()
        self.args_file = self.root / "gh-args"
        fake_gh = self.bin_dir / "gh"
        fake_gh.write_text(
            "#!/bin/sh\n"
            "printf '%s\\n' \"$*\" > \"$MOCK_GH_ARGS\"\n"
            "printf '%s' \"$MOCK_GH_RESULT\"\n"
            "exit \"${MOCK_GH_EXIT:-0}\"\n",
            encoding="utf-8",
        )
        fake_gh.chmod(0o755)

    def run_guard(self, conclusion: str, gh_exit: str = "0") -> subprocess.CompletedProcess[str]:
        env = os.environ.copy()
        env.update(
            {
                "PATH": f"{self.bin_dir}{os.pathsep}{env['PATH']}",
                "GITHUB_REPOSITORY": "teagramhq/teagram-server",
                "GITHUB_RUN_ID": "49704565859",
                "GH_TOKEN": "test-token",
                "MOCK_GH_ARGS": str(self.args_file),
                "MOCK_GH_RESULT": conclusion,
                "MOCK_GH_EXIT": gh_exit,
            }
        )
        return subprocess.run(
            ["bash", str(HELPER)],
            check=False,
            capture_output=True,
            text=True,
            env=env,
        )

    def test_allows_rerun_after_successful_initial_publication(self) -> None:
        result = self.run_guard("success")

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("safe to measure this rerun", result.stdout)
        args = self.args_file.read_text(encoding="utf-8")
        self.assertIn(
            "repos/teagramhq/teagram-server/actions/runs/49704565859/attempts/1/jobs?per_page=100",
            args,
        )
        self.assertIn('select(.name == "publish: k8s-images")', args)

    def test_refuses_rerun_when_initial_publication_did_not_succeed(self) -> None:
        for conclusion in ("failure", "cancelled", "skipped", ""):
            with self.subTest(conclusion=conclusion):
                result = self.run_guard(conclusion)

                self.assertNotEqual(result.returncode, 0)
                self.assertIn("Refusing workflow rerun", result.stderr)

    def test_refuses_rerun_when_github_api_fails(self) -> None:
        result = self.run_guard("success", gh_exit="1")

        self.assertNotEqual(result.returncode, 0)


if __name__ == "__main__":
    unittest.main()
