#!/usr/bin/env python3
"""Require the real-server fixture tests to run and pass in Go's JSON stream."""

from __future__ import annotations

import json
import os
import sys
from pathlib import Path
from typing import Iterable


PACKAGE = "github.com/teagramhq/teagram-server/test/e2e"
FIXTURE_TEST_PREFIX = "TestRealServerFixture"
REQUIRED_TESTS = frozenset(
    {
        "TestRealServerFixtureUsesCIPinnedBrowserImagesByDockerArchitecture",
        "TestRealServerFixtureInstallsPhotoWorkerFromServerRevision",
        "TestRealServerFixtureDatabaseHealthcheckUsesTCP",
        "TestRealServerFixtureUsesUniqueGitWorktreeRegistrationName",
        "TestRealServerFixtureValidatesDockerEndpointBeforeDaemonAccess",
        "TestRealServerFixtureValidatesDockerEndpointBeforeDaemonAccess/DOCKER_HOST",
        "TestRealServerFixtureValidatesDockerEndpointBeforeDaemonAccess/"
        "DOCKER_CONTEXT_overrides_DOCKER_HOST",
        "TestRealServerFixtureValidatesDockerEndpointBeforeDaemonAccess/saved_active_context",
        "TestRealServerFixtureValidatesDockerEndpointBeforeDaemonAccess/workspace-local_daemon_is_pinned",
        "TestRealServerFixtureRejectsLiveEndpointBeforeMutation",
        "TestRealServerFixtureRejectsMovingWebRevisionBeforeMutation",
        "TestRealServerFixtureAcceptsImmutableHistoricalRevisionPairBeforeMutation",
        "TestRealServerFixtureRejectsResourceCollisionBeforeMutation",
        "TestRealServerFixtureContextOutlivesCleanup",
        "TestRealServerFixtureContextOutlivesCleanup/fixture_cleanup",
        "TestRealServerFixturePreservesLaunchOrder",
        "TestRealServerFixtureSerializesGitWorktreeMutations",
        "TestRealServerFixture",
        "TestRealServerFixture/ArtifactAttachment",
        "TestRealServerFixtureArtifactAttachmentFailureCleanup",
        "TestRealServerFixtureArtifactMissingSameOriginResponseFailsAttach",
        "TestRealServerFixtureArtifactProductHostAttemptFailsRun",
        "TestRealServerFixtureArtifactWorkerStartupAttemptFailsRun",
        "TestRealServerFixtureArtifactControlledProbeURLAttemptFailsRun",
        "TestRealServerFixtureAcceptsProductionWebArtifact",
        "TestRealServerFixtureHistoricalWebArtifactShapeFailsStagingAudit",
        "TestRealServerFixtureAttemptsHistoricalRevisionPairAndFailsAtArtifactAudit",
        "TestRealServerFixtureCancellationDuringAttachmentCleanup",
        "TestRealServerFixtureStartupFailureCleanup",
        "TestRealServerFixtureReadinessTimeoutCleanup",
        "TestRealServerFixtureCleanupFailureIsNonzero",
        "TestRealServerFixtureRejectsTargetKeyMismatch",
        "TestRealServerFixtureCommandRunsCleanupOnDeadline",
        "TestRealServerFixtureCommandRunsCleanupWhileChildActive",
        "TestRealServerFixtureAuthProgressBuildIsTaggedAndProcessScoped",
        "TestRealServerFixtureAuthProgressControlOutcomesAreClosed",
        "TestRealServerFixtureAuthProgressMapsRejectedReferenceBindingToMalformed",
        "TestRealServerFixtureAuthProgressModeIsExplicit",
        "TestRealServerFixtureAuthProgressPairedCleanupRequiresBothLegsAndKeyRemoval",
        "TestRealServerFixtureAuthProgressPreservesPendingAtRunnerExit",
        "TestRealServerFixtureAuthProgressRejectsChangedArtifactBytesWithinOrBetweenLegs",
        "TestRealServerFixtureAuthProgressRejectsHistoricalDigestBinding",
        "TestRealServerFixtureAuthProgressRejectsImpossibleArithmetic",
        "TestRealServerFixtureAuthProgressRejectsImpossibleArithmetic/negative_pending",
        "TestRealServerFixtureAuthProgressRejectsImpossibleArithmetic/settled_exceeds_started",
        "TestRealServerFixtureAuthProgressRejectsImpossibleArithmetic/settled_total_mismatch",
        "TestRealServerFixtureAuthProgressRejectsMalformedReports",
        "TestRealServerFixtureAuthProgressRejectsMalformedReports/duplicate_key",
        "TestRealServerFixtureAuthProgressRejectsMalformedReports/extra_key",
        "TestRealServerFixtureAuthProgressRejectsMalformedReports/missing_nested_field",
        "TestRealServerFixtureAuthProgressRejectsMalformedReports/non_enum_boundary",
        "TestRealServerFixtureAuthProgressRejectsMalformedReports/non_integer",
        "TestRealServerFixtureAuthProgressRejectsMalformedReports/null_integer",
        "TestRealServerFixtureAuthProgressRejectsMalformedReports/out_of_range",
        "TestRealServerFixtureAuthProgressRejectsMalformedReports/trailing_data",
        "TestRealServerFixtureAuthProgressRequiresASetOncePreBaselineBinding",
        "TestRealServerFixtureAuthProgressStrictSchemaAndDeltas",
        "TestRealServerFixtureAuthProgressUnavailableReasonsAreClosedAndDeterministic",
        "TestRealServerFixtureAuthProgressUnavailableReasonsAreClosedAndDeterministic/cancellation_wins_combined_failures",
        "TestRealServerFixtureAuthProgressUnavailableReasonsAreClosedAndDeterministic/cancelled",
        "TestRealServerFixtureAuthProgressUnavailableReasonsAreClosedAndDeterministic/combined_exporter_failures",
        "TestRealServerFixtureAuthProgressUnavailableReasonsAreClosedAndDeterministic/counter_decreases",
        "TestRealServerFixtureAuthProgressUnavailableReasonsAreClosedAndDeterministic/counter_overflow",
        "TestRealServerFixtureAuthProgressUnavailableReasonsAreClosedAndDeterministic/counter_reset",
        "TestRealServerFixtureAuthProgressUnavailableReasonsAreClosedAndDeterministic/drop_at_first_boundary",
        "TestRealServerFixtureAuthProgressUnavailableReasonsAreClosedAndDeterministic/exporter_error_at_final_drain",
        "TestRealServerFixtureAuthProgressUnavailableReasonsAreClosedAndDeterministic/exporter_outstanding_drains",
        "TestRealServerFixtureAuthProgressUnavailableReasonsAreClosedAndDeterministic/exporter_panic",
        "TestRealServerFixtureAuthProgressUnavailableReasonsAreClosedAndDeterministic/final_export_remains_queued",
        "TestRealServerFixtureAuthProgressUnavailableReasonsAreClosedAndDeterministic/missing_runner_boundary",
        "TestRealServerFixtureAuthProgressUnavailableReasonsAreClosedAndDeterministic/report_incomplete",
        "TestRealServerFixtureAuthProgressUnavailableReasonsAreClosedAndDeterministic/setup_request_pending_at_baseline",
        "TestRealServerFixtureAuthProgressUnavailableReasonsAreClosedAndDeterministic/teardown_failure",
        "TestRealServerFixtureAuthProgressBrowserReportStrictSchema",
        "TestRealServerFixtureAuthProgressBrowserReportRejectsMalformedOrForeignOutput",
        "TestRealServerFixtureAuthProgressBrowserObservationPreservesMeasuredOutcomes",
        "TestRealServerFixtureAuthProgressBrowserControlsStayBeforeBaseline",
        "TestRealServerFixtureAuthProgressBrowserObservation",
        "TestRealServerFixtureTaggedParityAndPositiveControls",
    }
)
UPGRADE_GRID_TEST = "TestRealServerFixtureAuthProgressBrowserReportRequiresExactUpgradeGrid"
RUNNER_BINDING_TEST = "TestRealServerFixtureAuthProgressBrowserReportRunnerCheckoutBinding"
REQUIRED_TESTS |= frozenset(
    {
        UPGRADE_GRID_TEST,
        "TestRealServerFixtureAuthProgressBrowserReportRejectsLegacyRunnerProvenance",
        RUNNER_BINDING_TEST,
        RUNNER_BINDING_TEST + "/097794ab18ef853ca09c3491b9df4e9a702d0ca6",
        RUNNER_BINDING_TEST + "/877aeffca544728d415946d8e7ccb4aeae12df28",
        UPGRADE_GRID_TEST + "/missing_grid",
        UPGRADE_GRID_TEST + "/case_variant_grid",
        UPGRADE_GRID_TEST + "/runner_supplied_residual",
        UPGRADE_GRID_TEST + "/null_grid",
        UPGRADE_GRID_TEST + "/extra_context_bob",
        UPGRADE_GRID_TEST + "/extra_context_Alice",
        UPGRADE_GRID_TEST + "/extra_context_unattributed",
        UPGRADE_GRID_TEST + "/extra_phase",
    }
    | {
        f"{UPGRADE_GRID_TEST}/{mutation}_{context}"
        for mutation in ("missing", "case_variant")
        for context in ("alice", "control", "other")
    }
    | {
        f"{UPGRADE_GRID_TEST}/{mutation}_{context}/{phase}"
        for mutation in ("missing", "case_variant")
        for context in ("alice", "control", "other")
        for phase in ("pre_submit", "post_submit", "unknown")
    }
    | {
        f"{UPGRADE_GRID_TEST}/invalid_{context}/{phase}{suffix}"
        for context in ("alice", "control", "other")
        for phase in ("pre_submit", "post_submit", "unknown")
        for suffix in ("", "#01", "#02", "#03", "#04")
    }
)
WORKER_MAP_TEST = "TestRealServerFixtureAuthProgressBrowserReportWorkerMapKeysAreClosed"
REQUIRED_TESTS |= frozenset(
    {
        WORKER_MAP_TEST,
        "TestRealServerFixtureAuthProgressBrowserReportRetainsPartialFixedWorkerMaps",
    }
    | {
        f"{WORKER_MAP_TEST}/{case}"
        for case in (
            "extra_context", "renamed_context", "case_variant_context",
            "extra_control", "renamed_control", "case_variant_control",
        )
    }
)
OPTIONAL_RUNNER_TEST = "TestRealServerFixtureAuthProgressBrowserObservation"
RUNNER_CHECKOUT_ENV = "TEAGRAM_FIXTURE_AUTH_PROGRESS_RUNNER_CHECKOUT"
JSON_ACTIONS = frozenset(
    {"start", "run", "pause", "cont", "output", "pass", "bench", "fail", "skip"}
)
TERMINAL_ACTIONS = frozenset({"pass", "fail", "skip"})


class GateError(ValueError):
    """The Go test result stream does not prove complete fixture coverage."""


def verify_events(lines: Iterable[str]) -> None:
    events: list[dict[str, object]] = []
    for line_number, line in enumerate(lines, start=1):
        if not line.strip():
            continue
        try:
            event = json.loads(line)
        except json.JSONDecodeError as error:
            raise GateError(f"line {line_number} is not valid JSON") from error
        if not isinstance(event, dict):
            raise GateError(f"line {line_number} is not a JSON object")
        if event.get("Package") != PACKAGE:
            raise GateError(f"line {line_number} belongs to an unexpected package")
        action = event.get("Action")
        if not isinstance(action, str) or action not in JSON_ACTIONS:
            raise GateError(f"line {line_number} has an unsupported Go test action")
        test_name = event.get("Test")
        if test_name is not None and not isinstance(test_name, str):
            raise GateError(f"line {line_number} has an invalid test name")
        events.append(event)

    if not events:
        raise GateError("Go test produced no JSON events")

    if events[-1].get("Test") or events[-1].get("Action") != "pass":
        raise GateError("the final Go test JSON event is not a package pass")
    package_terminals = [
        event["Action"]
        for event in events
        if not event.get("Test") and event.get("Action") in TERMINAL_ACTIONS
    ]
    if not package_terminals or package_terminals[-1] != "pass":
        raise GateError("the e2e package did not report a final passing result")

    fixture_events = [
        event
        for event in events
        if isinstance(event.get("Test"), str)
        and event["Test"].startswith(FIXTURE_TEST_PREFIX)
    ]
    observed_tests = {event["Test"] for event in fixture_events}
    unexpected = observed_tests - REQUIRED_TESTS
    if unexpected:
        raise GateError("unlisted fixture tests: " + ", ".join(sorted(unexpected)))

    started = {
        event["Test"] for event in fixture_events if event.get("Action") == "run"
    }
    missing = REQUIRED_TESTS - observed_tests
    if missing:
        raise GateError("missing fixture tests: " + ", ".join(sorted(missing)))
    missing_runs = REQUIRED_TESTS - started
    if missing_runs:
        raise GateError("fixture tests did not start: " + ", ".join(sorted(missing_runs)))

    skipped = {
        event["Test"]
        for event in fixture_events
        if event.get("Action") == "skip" and isinstance(event.get("Test"), str)
    }
    unexpected_skips = skipped - {OPTIONAL_RUNNER_TEST}
    if unexpected_skips:
        raise GateError("fixture tests were skipped: " + ", ".join(sorted(unexpected_skips)))
    if OPTIONAL_RUNNER_TEST in skipped and os.environ.get(RUNNER_CHECKOUT_ENV):
        raise GateError(
            f"{OPTIONAL_RUNNER_TEST} was skipped although {RUNNER_CHECKOUT_ENV} is configured"
        )
    failed = {
        event["Test"]
        for event in fixture_events
        if event.get("Action") == "fail" and isinstance(event.get("Test"), str)
    }
    if failed:
        raise GateError("fixture tests failed: " + ", ".join(sorted(failed)))

    passed = {
        event["Test"]
        for event in fixture_events
        if event.get("Action") == "pass" and isinstance(event.get("Test"), str)
    }
    missing_passes = set(REQUIRED_TESTS - passed)
    if OPTIONAL_RUNNER_TEST in skipped and not os.environ.get(RUNNER_CHECKOUT_ENV):
        missing_passes.discard(OPTIONAL_RUNNER_TEST)
    if missing_passes:
        raise GateError(
            "fixture tests did not report pass: " + ", ".join(sorted(missing_passes))
        )


def main() -> int:
    if len(sys.argv) != 2:
        print(f"usage: {Path(sys.argv[0]).name} <go-test-json-file>", file=sys.stderr)
        return 2
    try:
        with Path(sys.argv[1]).open(encoding="utf-8") as result_file:
            verify_events(result_file)
    except (OSError, GateError) as error:
        print(f"real-server fixture gate rejected test results: {error}", file=sys.stderr)
        return 1
    print("real-server fixture gate verified all required tests", file=sys.stderr)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
