import os
from pathlib import Path
import subprocess
import tempfile
import unittest


SCRIPT = Path(__file__).with_name("run-linux-qemu-smoke.sh")
ROUTE_SCRIPT = Path(__file__).with_name("route-main-mips-smoke-failure.sh")
COMMIT = "0123456789abcdef0123456789abcdef01234567"


class LinuxQemuSmokeTests(unittest.TestCase):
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

    def test_main_smoke_failure_emits_the_ticket_route(self) -> None:
        result = self.run_ticket_route("timed-out", "passed")

        self.assertEqual(result.returncode, 1)
        self.assertIn("::error::mips-smoke failed", result.stdout)
        self.assertIn("category: phase-failure; phase: qemu-startup", result.stdout)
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


if __name__ == "__main__":
    unittest.main()
