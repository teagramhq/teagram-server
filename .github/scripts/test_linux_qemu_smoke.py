import os
from pathlib import Path
import subprocess
import tempfile
import unittest

from check_mips_smoke_publisher import has_publisher_job
from select_mips_smoke_artifact import select_artifact_name


SCRIPT = Path(__file__).with_name("run-linux-qemu-smoke.sh")
ROUTE_SCRIPT = Path(__file__).with_name("route-main-mips-smoke-failure.sh")
COMMIT = "0123456789abcdef0123456789abcdef01234567"


class LinuxQemuSmokeTests(unittest.TestCase):
    def test_detects_mips_smoke_publisher_across_job_pages(self) -> None:
        payload = [
            {"jobs": [{"name": "build: linux (mips)"}]},
            {"jobs": [{"name": "ops: publish-mips-smoke-results"}]},
        ]

        self.assertTrue(has_publisher_job(payload))

    def test_detects_publisher_when_only_an_earlier_attempt_has_it(self) -> None:
        latest_attempt = {"jobs": [{"name": "build: linux (mips)"}]}
        earlier_attempt = {"jobs": [{"name": "ops: publish-mips-smoke-results"}]}

        self.assertTrue(has_publisher_job([latest_attempt, earlier_attempt]))

    def test_skips_legacy_ci_run_without_mips_smoke_publisher(self) -> None:
        payload = {"jobs": [{"name": "build: linux (amd64)"}]}

        self.assertFalse(has_publisher_job(payload))

    def test_invalid_workflow_jobs_payload_fails_closed(self) -> None:
        with self.assertRaisesRegex(ValueError, "missing a jobs list"):
            has_publisher_job({"total_count": 0})

    def test_selects_highest_available_mips_smoke_artifact_attempt(self) -> None:
        payload = [
            {
                "artifacts": [
                    {"name": "mips-smoke-results-12345-1", "expired": False},
                    {"name": "mips-smoke-results-12345-4", "expired": False},
                    {"name": "mips-smoke-results-12345-7", "expired": True},
                    {"name": "mips-smoke-results-99999-9", "expired": False},
                    {"name": "unrelated-artifact", "expired": False},
                ]
            },
            {"artifacts": [{"name": "mips-smoke-results-12345-2", "expired": False}]},
        ]

        self.assertEqual(
            select_artifact_name(payload, "12345"),
            "mips-smoke-results-12345-4",
        )

    def test_mips_smoke_artifact_selection_fails_closed_when_missing(self) -> None:
        with self.assertRaisesRegex(ValueError, "no unexpired MIPS smoke result"):
            select_artifact_name(
                {"artifacts": [{"name": "mips-smoke-results-12345-1", "expired": True}]},
                "12345",
            )

    def test_selects_prior_attempt_when_partial_rerun_has_no_new_artifact(self) -> None:
        payload = {
            "artifacts": [
                {"name": "mips-smoke-results-12345-1", "expired": False},
                {"name": "mips-smoke-results-99999-2", "expired": False},
            ]
        }

        self.assertEqual(
            select_artifact_name(payload, "12345"),
            "mips-smoke-results-12345-1",
        )

    def run_smoke(
        self,
        emulator_body: str,
        *,
        timeout_seconds: int = 1,
        install_result: str = "available",
        install_exit_status: int = 127,
    ) -> tuple[subprocess.CompletedProcess[str], str, str]:
        temporary = tempfile.TemporaryDirectory(prefix="linux-qemu-smoke-")
        self.addCleanup(temporary.cleanup)
        root = Path(temporary.name)
        runner_temp = root / "runner"
        runner_temp.mkdir()
        binary = runner_temp / "teagramd"
        binary.write_text("binary", encoding="utf-8")
        binary.chmod(0o755)
        emulator = root / "qemu-fixture"
        emulator.write_text(f"#!/usr/bin/env bash\n{emulator_body}\n", encoding="utf-8")
        emulator.chmod(0o755)
        summary = root / "summary.md"
        output = root / "output.txt"
        env = os.environ.copy()
        env.update(
            {
                "GITHUB_OUTPUT": str(output),
                "GITHUB_SHA": COMMIT,
                "GITHUB_STEP_SUMMARY": str(summary),
                "QEMU_EMULATOR": str(emulator),
                "QEMU_INSTALL_EXIT_STATUS": str(install_exit_status),
                "QEMU_INSTALL_RESULT": install_result,
                "QEMU_SMOKE_TIMEOUT_SECONDS": str(timeout_seconds),
                "RUNNER_TEMP": str(runner_temp),
            }
        )
        result = subprocess.run(
            ["bash", str(SCRIPT)],
            check=False,
            capture_output=True,
            env=env,
            text=True,
            timeout=5,
        )
        return (
            result,
            summary.read_text(encoding="utf-8"),
            output.read_text(encoding="utf-8"),
        )

    def test_hung_smoke_times_out_and_reports_the_result(self) -> None:
        result, summary, output = self.run_smoke("sleep 30")

        self.assertEqual(result.returncode, 124)
        self.assertIn("MIPS startup smoke: timed out after 1s", result.stdout)
        self.assertIn("- Result: timed out after 1s", summary)
        self.assertEqual(output, "result=timed-out\n")

    def test_hung_pr_smoke_has_no_ticket_route(self) -> None:
        result, summary, output = self.run_smoke("sleep 30")

        self.assertEqual(result.returncode, 124)
        self.assertNotIn("::error::", result.stdout)
        self.assertIn("- Result: timed out after 1s", summary)
        self.assertEqual(output, "result=timed-out\n")

    def test_setup_timeout_is_reported_to_the_smoke_summary(self) -> None:
        result, summary, output = self.run_smoke(
            "exit 0",
            install_result="timed-out",
            install_exit_status=124,
        )

        self.assertEqual(result.returncode, 124)
        self.assertIn("unavailable (emulator setup timed-out)", summary)
        self.assertNotIn("::error::", result.stdout)
        self.assertEqual(output, "result=unavailable\n")

    def test_success_reports_passed(self) -> None:
        result, summary, output = self.run_smoke("exit 0")

        self.assertEqual(result.returncode, 0)
        self.assertNotIn("::error::", result.stdout)
        self.assertIn("- Result: passed", summary)
        self.assertEqual(output, "result=passed\n")

    def run_ticket_route(
        self, mips: str, mipsle: str
    ) -> subprocess.CompletedProcess[str]:
        env = os.environ.copy()
        env.update(
            {
                "GITHUB_SHA": COMMIT,
                "MIPS_SMOKE_RESULT": mips,
                "MIPSLE_SMOKE_RESULT": mipsle,
            }
        )
        return subprocess.run(
            ["bash", str(ROUTE_SCRIPT)],
            check=False,
            capture_output=True,
            env=env,
            text=True,
            timeout=5,
        )

    def run_ticket_route_from_artifact(
        self, contents: str
    ) -> subprocess.CompletedProcess[str]:
        temporary = tempfile.TemporaryDirectory(prefix="mips-smoke-results-")
        self.addCleanup(temporary.cleanup)
        result_file = Path(temporary.name) / "results.txt"
        result_file.write_text(contents, encoding="utf-8")
        env = os.environ.copy()
        env.update(
            {
                "GITHUB_SHA": COMMIT,
                "MIPS_SMOKE_RESULTS_FILE": str(result_file),
            }
        )
        return subprocess.run(
            ["bash", str(ROUTE_SCRIPT)],
            check=False,
            capture_output=True,
            env=env,
            text=True,
            timeout=5,
        )

    def test_main_smoke_failure_emits_the_ticket_route(self) -> None:
        result = self.run_ticket_route("timed-out", "passed")

        self.assertEqual(result.returncode, 1)
        self.assertIn("::error::mips-smoke failed", result.stdout)
        self.assertIn("category: phase-failure; phase: qemu-startup", result.stdout)
        self.assertIn("mips: timed-out; mipsle: passed", result.stdout)
        self.assertIn(f"checked-out commit: {COMMIT}", result.stdout)

    def test_manual_smoke_route_probe_payload_fails_only_the_separate_route(self) -> None:
        contents = (
            "mips=timed-out\n"
            "mipsle=passed\n"
            "mips_build=success\n"
            "mipsle_build=success\n"
            f"commit={COMMIT}\n"
        )
        result = self.run_ticket_route_from_artifact(contents)

        self.assertEqual(result.returncode, 1)
        self.assertIn("::error::mips-smoke failed", result.stdout)
        self.assertIn("mips: timed-out; mipsle: passed", result.stdout)
        self.assertIn(f"checked-out commit: {COMMIT}", result.stdout)

    def test_mipsle_smoke_failure_routes_when_mips_build_skips_smoke(self) -> None:
        result = self.run_ticket_route("", "timed-out")

        self.assertEqual(result.returncode, 1)
        self.assertIn("::error::mips-smoke failed", result.stdout)
        self.assertIn("mips: not-run; mipsle: timed-out", result.stdout)

    def test_no_smoke_failures_do_not_emit_a_ticket_route(self) -> None:
        result = self.run_ticket_route("passed", "passed")

        self.assertEqual(result.returncode, 0)
        self.assertNotIn("::error::", result.stdout)

    def test_unknown_smoke_result_fails_closed(self) -> None:
        result = self.run_ticket_route("unexpected", "passed")

        self.assertEqual(result.returncode, 2)
        self.assertNotIn("::error::", result.stdout)

    def test_artifact_smoke_failure_fails_the_separate_route_workflow(self) -> None:
        result = self.run_ticket_route_from_artifact(
            f"mips=timed-out\nmipsle=passed\nmips_build=success\n"
            f"mipsle_build=success\ncommit={COMMIT}\n"
        )

        self.assertEqual(result.returncode, 1)
        self.assertIn("::error::mips-smoke failed", result.stdout)
        self.assertIn("mips: timed-out; mipsle: passed", result.stdout)
        self.assertIn(f"checked-out commit: {COMMIT}", result.stdout)

    def test_passing_artifact_does_not_fail_the_route_workflow(self) -> None:
        result = self.run_ticket_route_from_artifact(
            f"mips=passed\nmipsle=passed\nmips_build=success\n"
            f"mipsle_build=success\ncommit={COMMIT}\n"
        )

        self.assertEqual(result.returncode, 0)
        self.assertNotIn("::error::", result.stdout)

    def test_incomplete_artifact_fails_closed(self) -> None:
        result = self.run_ticket_route_from_artifact(f"mips=passed\ncommit={COMMIT}\n")

        self.assertEqual(result.returncode, 2)
        self.assertIn(
            "::error::MIPS smoke result artifact is incomplete", result.stdout
        )

    def test_smoke_failure_routes_when_other_target_build_fails(self) -> None:
        result = self.run_ticket_route_from_artifact(
            f"mips=not-run\nmipsle=timed-out\nmips_build=failure\n"
            f"mipsle_build=success\ncommit={COMMIT}\n"
        )

        self.assertEqual(result.returncode, 1)
        self.assertIn("mips: not-run; mipsle: timed-out", result.stdout)

    def test_build_failure_without_a_smoke_failure_does_not_route_a_smoke_ticket(
        self,
    ) -> None:
        result = self.run_ticket_route_from_artifact(
            f"mips=not-run\nmipsle=passed\nmips_build=failure\n"
            f"mipsle_build=success\ncommit={COMMIT}\n"
        )

        self.assertEqual(result.returncode, 0)
        self.assertNotIn("::error::", result.stdout)

    def test_missing_smoke_result_after_a_successful_build_fails_closed(self) -> None:
        result = self.run_ticket_route_from_artifact(
            f"mips=not-run\nmipsle=passed\nmips_build=success\n"
            f"mipsle_build=success\ncommit={COMMIT}\n"
        )

        self.assertEqual(result.returncode, 1)
        self.assertIn("mips: not-run; mipsle: passed", result.stdout)


if __name__ == "__main__":
    unittest.main()
