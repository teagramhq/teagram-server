#!/usr/bin/env python3
"""Exercise the CI rerun guard without contacting GitHub."""

from __future__ import annotations

import os
from pathlib import Path
import subprocess
import tempfile
import unittest


HELPER = Path(__file__).with_name("verify_pr_k8s_publish_attempt.sh")


class K8sPublishRerunGuardTest(unittest.TestCase):
    def setUp(self) -> None:
        self.temp_dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp_dir.cleanup)
        self.root = Path(self.temp_dir.name)
        self.bin_dir = self.root / "bin"
        self.bin_dir.mkdir()
        self.args_file = self.root / "gh-args"
        fake_gh = self.bin_dir / "gh"
        fake_gh.write_text(
            "#!/usr/bin/env python3\n"
            "import os, re, sys\n"
            "path = next(arg for arg in sys.argv if '/attempts/' in arg)\n"
            "attempt = re.search(r'/attempts/(\\d+)/jobs', path).group(1)\n"
            "with open(os.environ['MOCK_GH_ARGS'], 'a', encoding='utf-8') as stream:\n"
            "    stream.write(' '.join(sys.argv[1:]) + '\\n')\n"
            "sys.stdout.write(os.environ.get('MOCK_GH_ATTEMPT_' + attempt, ''))\n"
            "raise SystemExit(int(os.environ.get('MOCK_GH_EXIT', '0')))\n",
            encoding="utf-8",
        )
        fake_gh.chmod(0o755)

    def run_guard(
        self,
        conclusions: dict[int, str],
        run_attempt: int,
        gh_exit: str = "0",
    ) -> tuple[subprocess.CompletedProcess[str], str]:
        env = os.environ.copy()
        env.update(
            {
                "PATH": f"{self.bin_dir}{os.pathsep}{env['PATH']}",
                "GITHUB_REPOSITORY": "teagramhq/teagram-server",
                "GITHUB_RUN_ID": "49704565859",
                "GITHUB_RUN_ATTEMPT": str(run_attempt),
                "GITHUB_OUTPUT": str(self.root / "github-output"),
                "GH_TOKEN": "test-token",
                "MOCK_GH_ARGS": str(self.args_file),
                "MOCK_GH_EXIT": gh_exit,
            }
        )
        for attempt, conclusion in conclusions.items():
            env[f"MOCK_GH_ATTEMPT_{attempt}"] = conclusion
        result = subprocess.run(
            ["bash", str(HELPER)],
            check=False,
            capture_output=True,
            text=True,
            env=env,
        )
        output_path = Path(env["GITHUB_OUTPUT"])
        output = output_path.read_text(encoding="utf-8") if output_path.exists() else ""
        return result, output

    def test_allows_first_publication_when_previous_attempt_was_skipped(self) -> None:
        result, output = self.run_guard({1: "skipped"}, run_attempt=2)

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("first successful publication", result.stdout)
        self.assertEqual(output, "publish=true\n")

    def test_skips_publication_after_any_prior_attempt_succeeded(self) -> None:
        result, output = self.run_guard(
            {1: "skipped", 2: "success"},
            run_attempt=3,
        )

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("already published on attempt 2", result.stdout)
        self.assertEqual(output, "publish=false\n")
        args = self.args_file.read_text(encoding="utf-8")
        self.assertIn(
            "repos/teagramhq/teagram-server/actions/runs/49704565859/attempts/1/jobs?per_page=100",
            args,
        )
        self.assertIn(
            "repos/teagramhq/teagram-server/actions/runs/49704565859/attempts/2/jobs?per_page=100",
            args,
        )
        self.assertIn('select(.name == "publish: k8s-images")', args)

    def test_refuses_rerun_when_prior_publication_state_is_uncertain(self) -> None:
        for conclusion in ("failure", "cancelled", ""):
            with self.subTest(conclusion=conclusion):
                result, _ = self.run_guard({1: conclusion}, run_attempt=2)

                self.assertNotEqual(result.returncode, 0)
                self.assertIn("Refusing workflow rerun", result.stderr)

    def test_refuses_rerun_when_github_api_fails(self) -> None:
        result, _ = self.run_guard({1: "skipped"}, run_attempt=2, gh_exit="1")

        self.assertNotEqual(result.returncode, 0)


if __name__ == "__main__":
    unittest.main()
