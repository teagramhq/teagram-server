#!/usr/bin/env python3
"""Keep cold Playwright apt downloads within their CI timeout budgets."""

from __future__ import annotations

import re
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parents[2]
WORKFLOW = ROOT / ".github/workflows/ci.yml"
REAL_CLIENT_WORKFLOW = ROOT / ".github/workflows/real-client-browser-flow.yml"


class PlaywrightAptTimeoutTests(unittest.TestCase):
    def test_lima_memory_soak_is_manual_and_separately_bounded(self) -> None:
        workflow = REAL_CLIENT_WORKFLOW.read_text(encoding="utf-8")
        self.assertRegex(
            workflow,
            r"(?ms)^      lima_memory_soak:\n"
            r'        description: .*one-hour idle memory soak\."\n'
            r"        required: false\n"
            r"        default: false\n"
            r"        type: boolean$",
        )
        browser_job = re.search(
            r"(?ms)^  real-client-browser-flow:\n(?P<body>.*?)(?=^  [A-Za-z0-9_-]+:\n|\Z)",
            workflow,
        )
        self.assertIsNotNone(browser_job, "real-client browser-flow job is missing")
        self.assertIn(
            "if: ${{ github.event_name != 'workflow_dispatch' || !inputs.lima_memory_soak }}",
            browser_job.group("body"),
        )
        self.assertRegex(browser_job.group("body"), r"(?m)^    timeout-minutes: 45$")
        job_match = re.search(
            r"(?ms)^  test-lima-memory-soak:\n(?P<body>.*?)(?=^  [A-Za-z0-9_-]+:\n|\Z)",
            workflow,
        )
        self.assertIsNotNone(job_match, "Lima memory-soak job is missing")
        job = job_match.group("body")
        self.assertIn('name: "test: lima-memory-soak"', job)
        self.assertIn(
            "if: ${{ github.event_name == 'workflow_dispatch' && inputs.lima_memory_soak }}",
            job,
        )
        self.assertRegex(job, r"(?m)^    timeout-minutes: 90$")
        self.assertRegex(
            job,
            r"(?m)^    permissions:\n"
            r"      actions: read\n"
            r"      contents: read\n"
            r"      packages: read$",
        )
        self.assertIn("timeout-minutes: 70", job)
        self.assertIn('LIMA_STARTUP_MEMORY_IDLE_SECONDS: "3600"', job)
        self.assertIn(
            "run: bash deploy/teagram-demo/lima/test-startup-memory.sh", job
        )

    def test_e2e_admin_budget_allows_both_cold_apt_attempts(self) -> None:
        workflow = WORKFLOW.read_text(encoding="utf-8")
        job_match = re.search(
            r"(?ms)^  test-e2e-admin:\n(.*?)(?=^  [a-z0-9-]+:|\Z)", workflow
        )
        self.assertIsNotNone(job_match, "e2e-admin job is missing")
        job = job_match.group(1)

        step_match = re.search(
            r"(?ms)^      - name: Install the system dependencies from the network\n"
            r"(.*?)(?=^      - name:|\Z)",
            job,
        )
        self.assertIsNotNone(step_match, "network apt install step is missing")
        step = step_match.group(1)

        job_timeout = re.search(r"(?m)^    timeout-minutes: (\d+)\s*$", job)
        step_timeout = re.search(r"(?m)^        timeout-minutes: (\d+)\s*$", step)
        attempt_timeout = re.search(
            r"(?m)^\s+setsid timeout --signal=KILL (\d+)m bash -c attempt_install &\s*$",
            step,
        )
        attempt_count = re.search(r"(?m)^\s+for attempt in 1 (\d+); do\s*$", step)
        for match, message in (
            (job_timeout, "e2e-admin job timeout is missing"),
            (step_timeout, "network apt install step timeout is missing"),
            (attempt_timeout, "bounded apt attempt timeout is missing"),
            (attempt_count, "apt retry count is missing"),
        ):
            self.assertIsNotNone(match, message)

        job_minutes = int(job_timeout.group(1))
        step_minutes = int(step_timeout.group(1))
        attempt_minutes = int(attempt_timeout.group(1))
        attempts = int(attempt_count.group(1))
        self.assertGreaterEqual(attempt_minutes, 8)
        self.assertGreater(step_minutes, attempt_minutes * attempts)
        self.assertGreater(job_minutes, step_minutes)

    def test_real_client_cold_install_has_apt_retry_and_job_budget(self) -> None:
        workflow = REAL_CLIENT_WORKFLOW.read_text(encoding="utf-8")
        job_match = re.search(
            r"(?ms)^  real-client-browser-flow:\n(.*?)(?=^  [a-z0-9-]+:|\Z)",
            workflow,
        )
        self.assertIsNotNone(job_match, "real-client browser-flow job is missing")
        job = job_match.group(1)

        retry_match = re.search(
            r"(?ms)^      - name: Configure bounded APT retries\n"
            r"(.*?)(?=^      - name:|\Z)",
            job,
        )
        self.assertIsNotNone(retry_match, "bounded APT retry configuration is missing")
        retry_step = retry_match.group(1)

        step_match = re.search(
            r"(?ms)^      - name: Install Chromium system dependencies from the network\n"
            r"(.*?)(?=^      - name:|\Z)",
            job,
        )
        self.assertIsNotNone(step_match, "Chromium dependency install step is missing")
        step = step_match.group(1)
        job_timeout = re.search(r"(?m)^    timeout-minutes: (\d+)\s*$", job)
        step_timeout = re.search(r"(?m)^        timeout-minutes: (\d+)\s*$", step)
        attempt_timeout = re.search(
            r"(?m)^\s+setsid timeout --signal=KILL (\d+)m bash -c attempt_install &\s*$",
            step,
        )
        attempt_count = re.search(r"(?m)^\s+for attempt in 1 (\d+); do\s*$", step)
        duration_guard = re.search(r"if \(\(elapsed >= (\d+)\)\); then", job)
        for match, message in (
            (job_timeout, "real-client job timeout is missing"),
            (step_timeout, "Chromium network dependency step timeout is missing"),
            (attempt_timeout, "bounded apt attempt timeout is missing"),
            (attempt_count, "apt retry count is missing"),
            (duration_guard, "complete-job duration guard is missing"),
        ):
            self.assertIsNotNone(match, message)

        job_minutes = int(job_timeout.group(1))
        step_minutes = int(step_timeout.group(1))
        attempt_minutes = int(attempt_timeout.group(1))
        attempts = int(attempt_count.group(1))
        self.assertGreaterEqual(step_minutes, 20)
        self.assertGreaterEqual(attempt_minutes, 8)
        self.assertEqual(attempts, 2)
        self.assertGreater(step_minutes, attempt_minutes * attempts)
        self.assertGreater(job_minutes, step_minutes + 15)
        self.assertEqual(int(duration_guard.group(1)), job_minutes * 60)
        for directive in (
            'Acquire::Retries "3";',
            'Acquire::http::Timeout "90";',
            'Acquire::https::Timeout "90";',
        ):
            with self.subTest(directive=directive):
                self.assertIn(directive, retry_step)


if __name__ == "__main__":
    unittest.main()
