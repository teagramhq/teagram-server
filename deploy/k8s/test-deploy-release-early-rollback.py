#!/usr/bin/env python3
"""Verify workload and replica rollback across post-apply release failures."""

from __future__ import annotations

import copy
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time


CONTROLLERS = (
    "statefulset/tailscale-proxy",
    "statefulset/postgres",
    "statefulset/rustfs",
    "statefulset/teagramd",
    "deployment/linklanding",
    "deployment/linkselector",
    "deployment/cloudflared",
)
TAILSCALE_PROXY_IMAGE = (
    "ghcr.io/tailscale/tailscale:v1.106.4@sha256:"
    "f35eb2bb8142b452a8f3bd04b163406200c3a28cb11437b539efdec9bad23a9c"
)
STALLED_JOB_DEADLINE_SECONDS = 2


def record(message: str) -> None:
    with Path(os.environ["DEPLOY_RELEASE_TEST_LOG"]).open(
        "a", encoding="utf-8"
    ) as log:
        log.write(message + "\n")


def mock_kubectl() -> int:
    state_path = Path(os.environ["DEPLOY_RELEASE_TEST_STATE"])
    state = json.loads(state_path.read_text(encoding="utf-8"))
    args = sys.argv[1:]

    def save() -> None:
        state_path.write_text(json.dumps(state), encoding="utf-8")

    if not args:
        print("mock kubectl: missing command", file=sys.stderr)
        return 2

    if state.get("rollback_api_deadline_elapsed"):
        request_timeout = next(
            (
                arg.split("=", maxsplit=1)[1]
                for arg in args
                if arg.startswith("--request-timeout=")
            ),
            "missing",
        )
        record(
            f"kubectl-after-expired-deadline request-timeout={request_timeout} "
            f"args={' '.join(args)}"
        )
        print("mock kubectl: API call made after rollback deadline", file=sys.stderr)
        return 42

    if state["proxy_api_unavailable"]:
        if state["proxy_api_failures_remaining"] > 0:
            state["proxy_api_failures_remaining"] -= 1
            save()
            record("proxy-api-call-failed")
            print(
                "Unable to connect to the server: connection reset by peer",
                file=sys.stderr,
            )
            return 1
        state["proxy_api_unavailable"] = False
        state["proxy_api_recoveries"] += 1
        record("proxy-api-ready")
        save()

    if args[0] == "apply":
        if "--dry-run=server" in args:
            record("dry-run")
            if "--output" in args and args[args.index("--output") + 1] == "name":
                print("job.batch/db-migrations-newfixture")
                print("job.batch/rustfs-init-newfixture")
            return 0
        state["applied"] = True
        for resource, template in state["failed_templates"].items():
            state["templates"][resource] = template
        for resource, template in state["candidate_templates"].items():
            state["templates"][resource] = template
            state["update_revisions"][resource] = f"candidate-{resource.split('/', maxsplit=1)[1]}"
        for resource in state["failed_templates"]:
            if resource in state["update_revisions"]:
                state["update_revisions"][resource] = f"candidate-{resource.split('/', maxsplit=1)[1]}"
        for resource, replicas in state["failed_replicas"].items():
            state["replicas"][resource] = replicas
        if os.environ["DEPLOY_RELEASE_TEST_CASE"] == "proxy-api-recovery":
            state["proxy_api_unavailable"] = True
            state["proxy_api_failures_remaining"] = 2
            state["proxy_pod_revision"] = state["update_revisions"]["statefulset/tailscale-proxy"]
            record("proxy-api-swapping phase=apply")
        if os.environ["DEPLOY_RELEASE_TEST_CASE"] == "lost-proxy-delete-response":
            state["proxy_pod_revision"] = state["update_revisions"]["statefulset/tailscale-proxy"]
        changed = sorted(
            set(state["failed_templates"]) | set(state["failed_replicas"])
        )
        record(f"apply changed={','.join(changed)} revisions=unchanged")
        save()
        if "--output" in args and args[args.index("--output") + 1] == "name":
            print("job.batch/db-migrations-newfixture")
            print("job.batch/rustfs-init-newfixture")
        return 0

    if args[0] == "wait":
        if "--for=delete" in args:
            job = next((arg for arg in args if arg.startswith("job/")), "")
            name = job.removeprefix("job/")
            if name not in state["ttl_cleanup_requested"]:
                print(f"mock kubectl: unexpected TTL cleanup wait for {job}", file=sys.stderr)
                return 2
            state["previous_failed_jobs"].remove(name)
            record(f"expired previous failed job={job}")
            save()
            return 0
        job = next((arg for arg in args if arg.startswith("job/")), "")
        print(f"mock kubectl: unsupported wait for {job}", file=sys.stderr)
        return 2

    if args[0] == "get":
        if len(args) < 2:
            print("mock kubectl: missing get resource", file=sys.stderr)
            return 2
        resource = args[1]
        if resource in {"deployment", "statefulset"} and len(args) >= 3:
            resource = f"{resource}/{args[2]}"
        if resource == "pod" and len(args) >= 3:
            resource = f"pod/{args[2]}"
        output = args[args.index("--output") + 1] if "--output" in args else ""
        if resource == "replicasets" and output == "json":
            items = []
            for deployment_resource in CONTROLLERS:
                if not deployment_resource.startswith("deployment/"):
                    continue
                name = deployment_resource.removeprefix("deployment/")
                revision = "1"
                if (
                    os.environ["DEPLOY_RELEASE_TEST_CASE"] == "lost-deployment-undo-response"
                    and state["applied"]
                    and deployment_resource == "deployment/linklanding"
                ):
                    revision = "7"
                items.append(
                    {
                        "metadata": {
                            "name": f"{name}-{name}-baseline-hash",
                            "labels": {"pod-template-hash": f"{name}-baseline-hash"},
                            "annotations": {
                                "deployment.kubernetes.io/revision": revision
                            },
                            "ownerReferences": [
                                {
                                    "kind": "Deployment",
                                    "name": name,
                                    "controller": True,
                                }
                            ],
                        },
                        "spec": {"template": state["baseline_templates"][deployment_resource]},
                    }
                )
            print(json.dumps({"items": items}))
            return 0
        if (
            os.environ["DEPLOY_RELEASE_TEST_CASE"] == "expired-retry-window"
            and state["applied"]
            and resource == "deployment/cloudflared"
            and state["rollback_stalled_requests_remaining"] > 0
        ):
            request_timeout = next(
                (
                    arg.split("=", maxsplit=1)[1]
                    for arg in args
                    if arg.startswith("--request-timeout=")
                ),
                "missing",
            )
            if request_timeout != "2s":
                print(
                    "mock kubectl: stalled API request had no bounded request timeout",
                    file=sys.stderr,
                )
                return 42
            state["rollback_stalled_requests_remaining"] -= 1
            state["rollback_api_deadline_elapsed"] = True
            save()
            record(f"rollback-api-stalled request-timeout={request_timeout}")
            time.sleep(float(request_timeout.removesuffix("s")) + 0.1)
            print(
                "net/http: request canceled "
                "(Client.Timeout exceeded while awaiting headers)",
                file=sys.stderr,
            )
            return 1
        if resource.startswith("job/") and output == "json":
            name = resource.removeprefix("job/")
            record(f"inspect job={resource}")
            if (
                os.environ["DEPLOY_RELEASE_TEST_CASE"] == "job-api-recovery"
                and state["applied"]
                and name == "db-migrations-newfixture"
                and not state["job_api_outage_started"]
            ):
                state["job_api_outage_started"] = True
                state["proxy_api_unavailable"] = True
                state["proxy_api_failures_remaining"] = 1
                save()
                record("job-api-swapping")
                print("Unable to connect to the server: connection reset by peer", file=sys.stderr)
                return 1
            if (
                os.environ["DEPLOY_RELEASE_TEST_CASE"] == "stalled-job-request"
                and state["applied"]
                and name == "db-migrations-newfixture"
            ):
                # A finite retry count could turn this into success.
                request_timeout = next(
                    (
                        arg.split("=", maxsplit=1)[1]
                        for arg in args
                        if arg.startswith("--request-timeout=")
                    ),
                    "missing",
                )
                if request_timeout == "missing":
                    print(
                        "mock kubectl: stalled Job request had no bounded request timeout",
                        file=sys.stderr,
                    )
                    return 42
                state["stalled_job_request_count"] += 1
                record(f"job-api-stalled request-timeout={request_timeout}")
                if state["stalled_job_request_count"] > 1:
                    save()
                    print(
                        "mock kubectl: unexpected extra stalled Job poll after fixture deadline",
                        file=sys.stderr,
                    )
                    return 42
                state["fixture_clock_seconds"] = STALLED_JOB_DEADLINE_SECONDS
                save()
                print(
                    "net/http: request canceled "
                    "(Client.Timeout exceeded while awaiting headers)",
                    file=sys.stderr,
                )
                return 1
            if not state["applied"]:
                if name not in state["previous_failed_jobs"]:
                    return 0
                status = {"conditions": [{"type": "Failed", "status": "True"}]}
            elif state["failure_phase"] == "wait" and not state["failure_observed"]:
                state["failure_observed"] = True
                record(f"immediate-post-apply-failure job={resource} revisions=unchanged")
                save()
                print("mock kubectl: immediate post-apply inspection failure", file=sys.stderr)
                return 42
            elif name in state["fresh_failed_jobs"]:
                state["failure_observed"] = True
                status = {"conditions": [{"type": "Failed", "status": "True"}]}
                save()
            else:
                status = {"conditions": [{"type": "Complete", "status": "True"}]}
            print(json.dumps({"kind": "Job", "metadata": {"name": name}, "status": status}))
            return 0
        if resource == "pods" and output == "json":
            if "--selector=app.kubernetes.io/name=tailscale-proxy" in args:
                proxy_resource = "statefulset/tailscale-proxy"
                container = state["templates"][proxy_resource]["spec"]["containers"][0]
                image = container["image"]
                revision = state["update_revisions"][proxy_resource]
                if os.environ["DEPLOY_RELEASE_TEST_CASE"] == "stale-proxy":
                    image = state["baseline_templates"][proxy_resource]["spec"]["containers"][0]["image"]
                    revision = state["baseline_update_revisions"][proxy_resource]
                print(
                    json.dumps(
                        {
                            "items": [
                                {
                                    "metadata": {
                                        "name": "tailscale-proxy-0",
                                        "labels": {"controller-revision-hash": revision},
                                        "ownerReferences": [
                                            {
                                                "kind": "StatefulSet",
                                                "name": "tailscale-proxy",
                                                "controller": True,
                                            }
                                        ],
                                    },
                                    "spec": {"containers": [{"name": "tailscale", "image": image}]},
                                    "status": {
                                        "conditions": [{"type": "Ready", "status": "True"}],
                                        "containerStatuses": [{"name": "tailscale", "ready": True}],
                                    },
                                }
                            ]
                        }
                    )
                )
                return 0
            if os.environ["DEPLOY_RELEASE_TEST_CASE"] in {
                "proxy-api-recovery",
                "lost-proxy-delete-response",
            }:
                print(
                    json.dumps(
                        {
                            "items": [
                                {
                                    "metadata": {
                                        "name": "tailscale-proxy-0",
                                        "uid": state["proxy_pod_uid"],
                                        "labels": {
                                            "controller-revision-hash": state["proxy_pod_revision"]
                                        },
                                        "ownerReferences": [
                                            {
                                                "kind": "StatefulSet",
                                                "name": "tailscale-proxy",
                                                "controller": True,
                                            }
                                        ],
                                    }
                                }
                            ]
                        }
                    )
                )
                return 0
            if "--selector=app.kubernetes.io/name=cloudflared" in args:
                print(
                    json.dumps(
                        {
                            "items": [
                                {
                                    "metadata": {"name": "cloudflared-fixture"},
                                    "status": {
                                        "podIP": "10.42.0.10",
                                        "conditions": [
                                            {"type": "Ready", "status": "True"}
                                        ],
                                    },
                                }
                            ]
                        }
                    )
                )
            else:
                print('{"items":[]}')
            return 0
        if resource == "pod/tailscale-proxy-0" and output == "json":
            if not state["proxy_pod_exists"]:
                return 0
            print(
                json.dumps(
                    {
                        "metadata": {
                            "name": "tailscale-proxy-0",
                            "uid": state["proxy_pod_uid"],
                            "labels": {
                                "controller-revision-hash": state["proxy_pod_revision"]
                            },
                            "ownerReferences": [
                                {
                                    "kind": "StatefulSet",
                                    "name": "tailscale-proxy",
                                    "controller": True,
                                }
                            ],
                        },
                        "status": {
                            "conditions": [{"type": "Ready", "status": "True"}]
                        },
                    }
                )
            )
            return 0
        if resource == "controllerrevision":
            print("1")
            return 0
        if resource in state["templates"]:
            if output == "json":
                if state["unstable_resource"] == resource:
                    observed_generation = 0
                else:
                    observed_generation = 2
                replicas = state["replicas"][resource]
                obj = {
                    "metadata": {"generation": 2},
                    "spec": {
                        "replicas": replicas,
                        "template": state["templates"][resource],
                    },
                    "status": {
                        "observedGeneration": observed_generation,
                        "replicas": replicas,
                        "updatedReplicas": replicas,
                        "readyReplicas": replicas,
                        "availableReplicas": replicas,
                        "currentRevision": state["update_revisions"].get(resource, ""),
                        "updateRevision": state["update_revisions"].get(resource, ""),
                    },
                }
                print(json.dumps(obj))
                return 0
            if output == "jsonpath={.spec.replicas}":
                print(state["replicas"][resource])
                return 0
            if output == "jsonpath={.status.readyReplicas}":
                print(state["replicas"][resource])
                return 0
            if output == "jsonpath={.status.updateRevision}":
                print(state["update_revisions"][resource])
                return 0
            if output == r"jsonpath={.metadata.annotations.deployment\.kubernetes\.io/revision}":
                print("1")
                return 0
        print(f"mock kubectl: unsupported get {resource} {output}", file=sys.stderr)
        return 2

    if args[0] == "rollout" and len(args) >= 3:
        action, resource = args[1:3]
        if action == "undo":
            request_timeout = next(
                (
                    arg.split("=", maxsplit=1)[1]
                    for arg in args
                    if arg.startswith("--request-timeout=")
                ),
                "missing",
            )
            record(
                f"rollout-undo-request resource={resource} "
                f"timeout={request_timeout}"
            )
            if (
                os.environ["DEPLOY_RELEASE_TEST_CASE"] == "stalled-rollback-request"
                and state["stalled_rollback_requests_remaining"] > 0
            ):
                state["stalled_rollback_requests_remaining"] -= 1
                save()
                if request_timeout != "10s":
                    print(
                        "mock kubectl: stalled API request had no bounded request timeout",
                        file=sys.stderr,
                    )
                    return 42
                time.sleep(0.02)
                print(
                    "net/http: request canceled "
                    "(Client.Timeout exceeded while awaiting headers)",
                    file=sys.stderr,
                )
                return 1
            expected_revision = (
                "7"
                if os.environ["DEPLOY_RELEASE_TEST_CASE"] == "lost-deployment-undo-response"
                and resource == "deployment/linklanding"
                else "1"
            )
            if resource not in state["templates"] or f"--to-revision={expected_revision}" not in args:
                print("mock kubectl: unexpected rollback target", file=sys.stderr)
                return 2
            if resource.startswith("deployment/"):
                record(f"rollout-undo-target resource={resource} revision={expected_revision}")
            if (
                os.environ["DEPLOY_RELEASE_TEST_CASE"] == "lost-deployment-undo-response"
                and resource == "deployment/linklanding"
                and state["deployment_undo_applied"]
            ):
                print("error: unable to find specified revision", file=sys.stderr)
                return 1
            if os.environ["DEPLOY_RELEASE_TEST_CASE"] == "rollback-deadline-resets":
                delay = 1.05
                state["rollback_undo_elapsed_seconds"] += delay
                save()
                time.sleep(delay)
            state["templates"][resource] = state["baseline_templates"][resource]
            if resource in state["baseline_update_revisions"]:
                state["update_revisions"][resource] = state["baseline_update_revisions"][resource]
            record(f"undo resource={resource} revision={expected_revision}")
            if (
                os.environ["DEPLOY_RELEASE_TEST_CASE"] == "lost-deployment-undo-response"
                and resource == "deployment/linklanding"
            ):
                state["deployment_undo_applied"] = True
                save()
                print("Unable to connect to the server: connection reset by peer", file=sys.stderr)
                return 1
            if resource == "statefulset/tailscale-proxy" and \
                os.environ["DEPLOY_RELEASE_TEST_CASE"] == "proxy-api-recovery":
                state["proxy_api_unavailable"] = True
                state["proxy_api_failures_remaining"] = 2
                record("proxy-api-swapping phase=rollback")
            save()
            return 0
        if action == "status":
            record(f"rollout-status resource={resource}")
            if (
                os.environ["DEPLOY_RELEASE_TEST_CASE"] == "slow-rollout"
                and resource == "deployment/linklanding"
            ):
                request_timeout = next(
                    (
                        arg.split("=", maxsplit=1)[1]
                        for arg in args
                        if arg.startswith("--request-timeout=")
                    ),
                    "none",
                )
                operation_timeout = next(
                    (
                        arg.split("=", maxsplit=1)[1]
                        for arg in args
                        if arg.startswith("--timeout=")
                    ),
                    "missing",
                )
                started = time.monotonic()
                time.sleep(10.1)
                elapsed = time.monotonic() - started
                state["slow_rollout_elapsed_seconds"] = elapsed
                state["slow_rollout_operation_timeout"] = operation_timeout
                state["slow_rollout_request_timeout"] = request_timeout
                record(
                    f"slow-rollout elapsed={elapsed:.2f}s "
                    f"operation-timeout={operation_timeout} "
                    f"request-timeout={request_timeout}"
                )
                save()
                if operation_timeout != "300s":
                    print("mock kubectl: rollout timeout was not preserved", file=sys.stderr)
                    return 42
                if request_timeout != "none":
                    try:
                        request_timeout_seconds = float(request_timeout.removesuffix("s"))
                    except ValueError:
                        print("mock kubectl: invalid request timeout", file=sys.stderr)
                        return 42
                    if request_timeout_seconds < elapsed:
                        print(
                            "net/http: request canceled "
                            "(Client.Timeout exceeded while awaiting headers)",
                            file=sys.stderr,
                        )
                        return 1
            return 0

    if args[0] == "patch" and len(args) >= 2:
        resource = args[1]
        patch = json.loads(args[args.index("--patch") + 1])
        if resource.startswith("job/"):
            name = resource.removeprefix("job/")
            if name not in state["previous_failed_jobs"] or \
                patch.get("spec", {}).get("ttlSecondsAfterFinished") != 0:
                print(f"mock kubectl: unexpected job retry patch for {resource}", file=sys.stderr)
                return 2
            state["ttl_cleanup_requested"].append(name)
            record(f"patch failed-job-ttl=0 job={resource}")
            save()
            return 0
        state["replicas"][resource] = patch["spec"]["replicas"]
        record(f"patch resource={resource} replicas={state['replicas'][resource]}")
        save()
        return 0

    if args[0] == "delete" and any(arg.startswith("--raw=") for arg in args):
        raw_path = next(arg.removeprefix("--raw=") for arg in args if arg.startswith("--raw="))
        filename = args[args.index("--filename") + 1]
        delete_options = json.loads(Path(filename).read_text(encoding="utf-8"))
        expected_uid = delete_options.get("preconditions", {}).get("uid")
        actual_uid = state["proxy_pod_uid"]
        record(f"raw-delete pod=tailscale-proxy-0 uid={expected_uid} path={raw_path}")
        if raw_path != "/api/v1/namespaces/teagram/pods/tailscale-proxy-0":
            print("mock kubectl: unexpected raw delete path", file=sys.stderr)
            return 2
        if expected_uid != actual_uid:
            record(
                f"raw-delete-conflict uid={expected_uid} actual={actual_uid}"
            )
            print("Error from server (Conflict): UID precondition mismatch", file=sys.stderr)
            return 1
        state["proxy_pod_exists"] = False
        state["proxy_pod_revision"] = state["baseline_update_revisions"][
            "statefulset/tailscale-proxy"
        ]
        if (
            os.environ["DEPLOY_RELEASE_TEST_CASE"] == "lost-proxy-delete-response"
            and state["lost_delete_responses_remaining"] > 0
        ):
            state["lost_delete_responses_remaining"] -= 1
            state["proxy_pod_exists"] = True
            state["proxy_pod_uid"] = "proxy-replacement-uid"
            record("raw-delete-applied response=lost replacement=proxy-replacement-uid")
            save()
            print("Unable to connect to the server: connection reset by peer", file=sys.stderr)
            return 1
        record("raw-delete-applied response=received")
        save()
        return 0

    if args[0] == "delete" and len(args) >= 2 and args[1] == "pod":
        pod = args[2]
        record(f"delete pod={pod}")
        if pod == "tailscale-proxy-0":
            state["proxy_pod_revision"] = state["baseline_update_revisions"][
                "statefulset/tailscale-proxy"
            ]
            save()
        return 0

    if args[0] == "logs" and len(args) >= 2 and args[1].startswith("job/"):
        request_timeout = next(
            (
                arg.split("=", maxsplit=1)[1]
                for arg in args
                if arg.startswith("--request-timeout=")
            ),
            "missing",
        )
        record(f"logs {args[1]} request-timeout={request_timeout}")
        print(f"mock job logs for {args[1]}")
        return 0

    print(f"mock kubectl: unsupported command {' '.join(args)}", file=sys.stderr)
    return 2


def mock_external_command() -> int:
    command = Path(sys.argv[0]).name
    if command == "curl":
        args = sys.argv[1:]
        url = next((arg for arg in args if arg.startswith(("http://", "https://"))), "")
        destination = args[args.index("--output") + 1]
        if url == "https://invalid.example/client":
            record("smoke-discovery-failed")
            print("mock curl: invalid discovery URL", file=sys.stderr)
            return 22
        content = (
            '{"mtproto":{"rsa_spki":"fixture"}}'
            if ".well-known/" in url
            else "Open this in Teagram"
        )
        Path(destination).write_text(content, encoding="utf-8")
        return 0
    if command == "docker":
        # --network host alone does not give a container the host's resolver.
        if "/etc/resolv.conf:/etc/resolv.conf:ro" not in sys.argv[1:]:
            print("mock docker: the smoke container lacks the host resolver", file=sys.stderr)
            return 1
        return 0
    if command == "sleep":
        duration = float(sys.argv[1]) if len(sys.argv) > 1 else 0
        time.sleep(min(duration, 0.01))
        return 0
    print(f"unexpected external command: {command}", file=sys.stderr)
    return 2


def fixture_templates() -> dict[str, dict[str, object]]:
    templates: dict[str, dict[str, object]] = {}
    for resource in CONTROLLERS:
        name = resource.split("/", maxsplit=1)[1]
        container = {"name": name, "image": f"example/{name}:baseline"}
        if resource == "statefulset/tailscale-proxy":
            container = {
                "name": "tailscale",
                "image": "ghcr.io/tailscale/tailscale:v1.104.4@sha256:" + "1" * 64,
            }
        if resource == "statefulset/teagramd":
            container["env"] = [
                {"name": "TG_CLIENT_ADDR_CF_PROXY_CIDRS", "value": "10.42.0.0/16"},
                {"name": "TG_BOT_API_PUBLIC_PROXY_CIDRS", "value": "10.42.0.0/16"},
            ]
        templates[resource] = {
            "metadata": {"labels": {"fixture": name}},
            "spec": {"containers": [container]},
        }
    return templates


def run_case(case: str, failed_resource: str | None, failure_phase: str,
             replica_change: int | None = None, unstable_resource: str | None = None,
             existing_failed_job: str | None = None,
             fresh_failed_job: str | None = None) -> list[str]:
    repo_root = Path(__file__).resolve().parents[2]
    release_script = repo_root / "deploy/k8s/deploy-release.sh"
    baseline_templates = fixture_templates()
    failed_templates: dict[str, dict[str, object]] = {}
    failed_replicas: dict[str, int] = {}
    candidate_templates: dict[str, dict[str, object]] = {}
    proxy_template = copy.deepcopy(baseline_templates["statefulset/tailscale-proxy"])
    proxy_template["spec"]["containers"][0]["image"] = TAILSCALE_PROXY_IMAGE
    candidate_templates["statefulset/tailscale-proxy"] = proxy_template
    if case in {"proxy-api-recovery", "rollback-deadline-resets"}:
        for resource in CONTROLLERS:
            if resource == "statefulset/tailscale-proxy":
                continue
            changed = copy.deepcopy(baseline_templates[resource])
            changed["spec"]["containers"][0]["image"] = "example/failed-release"
            failed_templates[resource] = changed
    if failed_resource and replica_change is None:
        changed = copy.deepcopy(baseline_templates[failed_resource])
        changed["spec"]["containers"][0]["image"] = "example/failed-release"
        failed_templates[failed_resource] = changed
    if replica_change is not None:
        failed_replicas["deployment/cloudflared"] = replica_change
    update_revisions = {
        resource: f"baseline-{resource.split('/', maxsplit=1)[1]}"
        for resource in CONTROLLERS
        if resource.startswith("statefulset/")
    }
    baseline_update_revisions = copy.deepcopy(update_revisions)
    state = {
        "applied": False,
        "failure_observed": False,
        "proxy_api_unavailable": False,
        "proxy_api_failures_remaining": 0,
        "proxy_api_recoveries": 0,
        "job_api_outage_started": False,
        "stalled_rollback_requests_remaining": (
            1 if case == "stalled-rollback-request" else 0
        ),
        "rollback_stalled_requests_remaining": (
            1 if case == "expired-retry-window" else 0
        ),
        "rollback_api_deadline_elapsed": False,
        "rollback_undo_elapsed_seconds": 0.0,
        "deployment_undo_applied": False,
        "slow_rollout_elapsed_seconds": 0,
        "slow_rollout_operation_timeout": "missing",
        "slow_rollout_request_timeout": "missing",
        "stalled_job_request_count": 0,
        "fixture_clock_seconds": 0,
        "proxy_pod_revision": baseline_update_revisions["statefulset/tailscale-proxy"],
        "proxy_pod_uid": "proxy-stale-uid",
        "proxy_pod_exists": True,
        "lost_delete_responses_remaining": (
            1 if case == "lost-proxy-delete-response" else 0
        ),
        "failure_phase": failure_phase,
        "previous_failed_jobs": [existing_failed_job] if existing_failed_job else [],
        "fresh_failed_jobs": [fresh_failed_job] if fresh_failed_job else [],
        "ttl_cleanup_requested": [],
        "baseline_templates": baseline_templates,
        "baseline_update_revisions": baseline_update_revisions,
        "candidate_templates": candidate_templates,
        "failed_templates": failed_templates,
        "templates": copy.deepcopy(baseline_templates),
        "baseline_replicas": {resource: 1 for resource in CONTROLLERS},
        "failed_replicas": failed_replicas,
        "replicas": {resource: 1 for resource in CONTROLLERS},
        "update_revisions": update_revisions,
        "unstable_resource": unstable_resource,
    }

    with tempfile.TemporaryDirectory(prefix=f"deploy-release-{case}-") as temp:
        temp_path = Path(temp)
        bin_path = temp_path / "bin"
        script_dir = temp_path / "deploy" / "k8s"
        runner_temp = temp_path / "runner"
        bin_path.mkdir()
        script_dir.mkdir(parents=True)
        runner_temp.mkdir()
        state_path = temp_path / "state.json"
        log_path = temp_path / "test.log"
        state_path.write_text(json.dumps(state), encoding="utf-8")
        log_path.write_text("", encoding="utf-8")
        manifest_path = temp_path / "manifest.yaml"
        manifest_path.write_text(
            "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: rollback-fixture\n",
            encoding="utf-8",
        )
        retry_deadlines = {
            "expired-retry-window": 2,
            "rollback-deadline-resets": 4,
        }
        script_text = release_script.read_text(encoding="utf-8")
        if case in retry_deadlines:
            retry_timeout = "readonly kubectl_api_retry_timeout_seconds=300"
            if retry_timeout not in script_text:
                raise AssertionError("could not find the Kubernetes API retry timeout")
            script_text = script_text.replace(
                retry_timeout,
                f"readonly kubectl_api_retry_timeout_seconds={retry_deadlines[case]}",
                1,
            )
        if case == "stalled-job-request":
            job_wait = 'wait_for_job "$migration_job" 900'
            if job_wait not in script_text:
                raise AssertionError("could not find the migration Job deadline")
            script_text = script_text.replace(
                job_wait,
                f'wait_for_job "$migration_job" {STALLED_JOB_DEADLINE_SECONDS}',
                1,
            )
            if "SECONDS" not in script_text:
                raise AssertionError("could not find the deploy clock")
            # Keep runner pauses from consuming the fixture's Job retry deadline.
            script_text = script_text.replace("SECONDS", "$(fixture_clock_seconds)")
            if "SECONDS" in script_text:
                raise AssertionError("the fixture still uses the real deploy clock")
            clock_function = (
                "set -Eeuo pipefail\n"
                "fixture_clock_seconds() {\n"
                "  jq --raw-output '.fixture_clock_seconds' "
                "\"$DEPLOY_RELEASE_TEST_STATE\"\n"
                "}\n"
            )
            script_text = script_text.replace(
                "set -Eeuo pipefail\n",
                clock_function,
                1,
            )
        (script_dir / "deploy-release.sh").write_text(script_text, encoding="utf-8")
        shutil.copyfile(
            repo_root / "deploy/k8s/verify-cloudflared-client-address-trust.py",
            script_dir / "verify-cloudflared-client-address-trust.py",
        )
        shutil.copyfile(repo_root / "deploy/k8s/smoke-production.sh", script_dir / "smoke-production.sh")
        (script_dir / "initialize-channel-post-expiring-summaries.sh").write_text(
            "#!/usr/bin/env bash\n"
            "if [[ ${DEPLOY_RELEASE_TEST_CASE:-} == maintenance ]]; then\n"
            "  printf 'maintenance-failed\\n' >> \"$DEPLOY_RELEASE_TEST_LOG\"\n"
            "  exit 42\n"
            "fi\n"
            "exit 0\n",
            encoding="utf-8",
        )
        for command in ("kubectl", "curl", "docker", "sleep"):
            mock_command = bin_path / command
            shutil.copyfile(Path(__file__).resolve(), mock_command)
            mock_command.chmod(0o755)

        env = os.environ.copy()
        env.update(
            {
                "PATH": f"{bin_path}{os.pathsep}{env['PATH']}",
                "DEPLOY_RELEASE_TEST_STATE": str(state_path),
                "DEPLOY_RELEASE_TEST_LOG": str(log_path),
                "DEPLOY_RELEASE_TEST_CASE": case,
                "RUNNER_TEMP": str(runner_temp),
                "ROLLOUT_TIMEOUT": "300s",
                "TEAGRAMD_IMAGE": "ghcr.io/teagramhq/teagramd:ci",
                "TAILSCALE_PROXY_IMAGE": TAILSCALE_PROXY_IMAGE,
                "MT_PROTO_ENDPOINT": "127.0.0.1:2443",
                "DISCOVERY_URL": (
                    "https://invalid.example/client"
                    if case == "smoke"
                    else "https://fixture.example/.well-known/client"
                ),
                "LINK_SMOKE_URL": "https://fixture.example/+k3s-smoke",
            }
        )
        if case == "proxy-verification-skipped":
            env["TAILSCALE_PROXY_IMAGE"] = ""
        result = subprocess.run(
            ["bash", str(script_dir / "deploy-release.sh"), str(manifest_path), "a" * 40],
            cwd=repo_root,
            env=env,
            text=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            check=False,
        )

        final_state = json.loads(state_path.read_text(encoding="utf-8"))
        log = log_path.read_text(encoding="utf-8")
        failures = []
        expected_success = failure_phase == "success"
        if expected_success and result.returncode != 0:
            failures.append("deploy did not recover after clearing a previous failed Job")
        if not expected_success and result.returncode == 0:
            failures.append("deploy unexpectedly succeeded after the injected failure")
        if failure_phase == "wait" and not final_state["failure_observed"]:
            failures.append("the early post-apply failure was not injected")
        if fresh_failed_job and not final_state["failure_observed"]:
            failures.append("the newly applied Job failure was not detected")
        if failure_phase == "unstable" and final_state["applied"]:
            failures.append("an unstable baseline was applied")
        if "apply changed=" in log and "revisions=unchanged" not in log:
            failures.append("the injected spec changed after controller status advanced")
        if case == "smoke" and "smoke-discovery-failed" not in log:
            failures.append("the smoke check did not fail on the bad discovery URL")
        if case == "maintenance" and "maintenance-failed" not in log:
            failures.append("the maintenance command failure was not injected")
        if case == "proxy-api-recovery":
            if "Job db-migrations-newfixture failed; logs follow" not in result.stdout:
                failures.append("the release did not fail after the proxy API recovered")
            if final_state["proxy_api_recoveries"] != 2:
                failures.append("the proxy API did not recover after both template swaps")
            if log.count("proxy-api-call-failed") != 4:
                failures.append("the fake API did not fail every call during both proxy swaps")
            if "raw-delete-applied response=received" not in log:
                failures.append("rollback did not delete the stale proxy pod")
        if case == "job-api-recovery":
            if "job-api-swapping" not in log:
                failures.append("the fake API did not stall during Job polling")
            if "Kubernetes API unavailable; retrying kubectl get" not in result.stdout:
                failures.append("the transient Job API outage was not logged")
            if "invalid API response while waiting for Job" in result.stdout:
                failures.append("the retry notice corrupted the captured Job JSON")
            if "Job db-migrations-newfixture failed; logs follow" not in result.stdout:
                failures.append("Job polling did not resume after the API recovered")
        if case == "lost-proxy-delete-response":
            if "raw-delete-applied response=lost replacement=proxy-replacement-uid" not in log:
                failures.append("the fake API did not lose the successful stale-Pod delete response")
            if "raw-delete-conflict uid=proxy-stale-uid actual=proxy-replacement-uid" not in log:
                failures.append("the retry did not retain the stale Pod UID precondition")
            if final_state["proxy_pod_uid"] != "proxy-replacement-uid":
                failures.append("the healthy replacement proxy Pod was deleted")
        if case == "lost-deployment-undo-response":
            if not final_state["deployment_undo_applied"]:
                failures.append("the Deployment undo did not apply before its response was lost")
            if "rollout-undo-target resource=deployment/linklanding revision=7" not in log:
                failures.append("rollback did not resolve the Deployment baseline by ReplicaSet hash")
            if "rollback=undo-confirmed resource=deployment/linklanding revision=1 revision_name=linklanding-baseline-hash" not in result.stdout:
                failures.append("rollback did not recognize the already-restored Deployment template")
        if case == "stalled-job-request":
            job_requests = [
                line
                for line in log.splitlines()
                if line.startswith("job-api-stalled request-timeout=")
            ]
            expected_request = (
                f"job-api-stalled request-timeout={STALLED_JOB_DEADLINE_SECONDS}s"
            )
            if job_requests != [expected_request]:
                failures.append(
                    "the stalled Job poll did not use its bounded two-second deadline"
                )
            if final_state["stalled_job_request_count"] != 1:
                failures.append(
                    "the stalled Job retry loop issued an extra poll at its deadline"
                )
            if final_state["fixture_clock_seconds"] != STALLED_JOB_DEADLINE_SECONDS:
                failures.append("the stalled Job timeout did not advance the fixture clock")
            if "logs job/db-migrations-newfixture request-timeout=10s" not in log:
                failures.append("the final Job log fetch was not bounded to 10 seconds")
            if "retry deadline expired for kubectl get" not in result.stdout:
                failures.append("the stalled Job API did not exhaust its bounded retry deadline")
            if "deploy=failed sha=" not in result.stdout:
                failures.append("the stalled Job request prevented the rollback handler")
        if case == "proxy-verification-skipped":
            if "tailscale-proxy=skipped" not in result.stdout:
                failures.append("an empty optional proxy image was not reported as skipped")
            if "tailscale-proxy=verified" in result.stdout:
                failures.append("proxy verification ran without an expected image pin")
        if case == "slow-rollout":
            if final_state["slow_rollout_elapsed_seconds"] <= 10:
                failures.append("the rollout did not stay in progress for more than 10 seconds")
            if final_state["slow_rollout_operation_timeout"] != "300s":
                failures.append("the operation timeout was not preserved for the slow rollout")
            request_timeout = final_state["slow_rollout_request_timeout"]
            if request_timeout != "none":
                try:
                    request_timeout_seconds = float(request_timeout.removesuffix("s"))
                except ValueError:
                    request_timeout_seconds = 0
                if request_timeout_seconds <= final_state["slow_rollout_elapsed_seconds"]:
                    failures.append("the request timeout cut off the slow rollout")
        if existing_failed_job:
            resource = f"job/{existing_failed_job}"
            if f"patch failed-job-ttl=0 job={resource}" not in log:
                failures.append(f"previous failed Job {resource} was not expired for retry")
            if existing_failed_job in final_state["previous_failed_jobs"]:
                failures.append(f"previous failed Job {resource} was not removed before apply")
            if f"mock job logs for {resource}" not in result.stdout:
                failures.append(f"logs for previous failed Job {resource} were not printed")
        if fresh_failed_job:
            resource = f"job/{fresh_failed_job}"
            if f"Job {fresh_failed_job} failed; logs follow" not in result.stdout:
                failures.append(f"new failed Job {resource} did not produce a named failure")
            if f"mock job logs for {resource}" not in result.stdout or f"logs {resource}" not in log:
                failures.append(f"logs for newly failed Job {resource} were not printed")

        expected_rollbacks = set(failed_templates) | set(failed_replicas)
        if not expected_success and failure_phase != "unstable":
            expected_rollbacks.add("statefulset/tailscale-proxy")
            for resource in CONTROLLERS:
                name = resource.split("/", maxsplit=1)[1]
                revision_name = (
                    state["baseline_update_revisions"][resource]
                    if resource.startswith("statefulset/")
                    else f"{name}-baseline-hash"
                )
                marker = (
                    f"rollback=baseline resource={resource} revision=1 "
                    f"revision_name={revision_name} replicas=1"
                )
                if marker not in result.stdout:
                    failures.append(f"the early rollback baseline was not logged for {resource}")
        if case == "expired-retry-window":
            for resource in CONTROLLERS:
                marker = f"rollback=failed resource={resource} revision="
                if marker not in result.stdout:
                    failures.append(f"rollback failure was not reported for {resource}")
        else:
            for resource in expected_rollbacks:
                marker = f"rollback=verified resource={resource} revision=1"
                if marker not in result.stdout:
                    failures.append(f"rollback was not verified for {resource}")
        expected_templates = copy.deepcopy(baseline_templates)
        if expected_success or case == "expired-retry-window":
            expected_templates.update(candidate_templates)
        if final_state["templates"] != expected_templates:
            failures.append("workload templates do not match the expected release state")
        if final_state["replicas"] != state["baseline_replicas"]:
            failures.append("post-failure replica counts do not match their baselines")
        if case in {"proxy-api-recovery", "rollback-deadline-resets"}:
            rollback_order = [
                line.split("undo resource=", maxsplit=1)[1].split()[0]
                for line in log.splitlines()
                if line.startswith("undo resource=")
            ]
            expected_order = list(reversed(CONTROLLERS))
            if rollback_order != expected_order:
                failures.append(
                    "rollback did not restore controllers in reverse order "
                    f"({rollback_order!r})"
                )
        if case == "rollback-deadline-resets":
            if final_state["rollback_undo_elapsed_seconds"] <= 4:
                failures.append("earlier rollbacks did not exceed the per-controller deadline")
            if len(
                [line for line in log.splitlines() if line.startswith("undo resource=")]
            ) != len(CONTROLLERS):
                failures.append("not every controller was restored after repeated deadline resets")
        if case == "stalled-rollback-request":
            undo_requests = [
                line
                for line in log.splitlines()
                if line.startswith(
                    "rollout-undo-request resource=statefulset/tailscale-proxy "
                )
            ]
            if undo_requests != [
                "rollout-undo-request resource=statefulset/tailscale-proxy timeout=10s",
                "rollout-undo-request resource=statefulset/tailscale-proxy timeout=10s",
            ]:
                failures.append(
                    "rollback did not retry the stalled proxy request with a bounded timeout"
                )
            if final_state["stalled_rollback_requests_remaining"] != 0:
                failures.append("the stalled rollback API request was not injected")
        if case == "expired-retry-window":
            if not final_state["rollback_api_deadline_elapsed"]:
                failures.append("the rollback API request did not outlast its retry deadline")
            if final_state["rollback_stalled_requests_remaining"] != 0:
                failures.append("the stalled rollback API request was not injected")
            if "rollback-api-stalled request-timeout=2s" not in log:
                failures.append("the stalled rollback request was not bounded to its deadline")
            later_requests = [
                line
                for line in log.splitlines()
                if line.startswith("kubectl-after-expired-deadline ")
            ]
            if not later_requests:
                failures.append("later controllers were not attempted after a fresh deadline")
            for line in later_requests:
                timeout = line.split("request-timeout=", maxsplit=1)[1].split()[0]
                try:
                    timeout_seconds = float(timeout.removesuffix("s"))
                except ValueError:
                    timeout_seconds = 0
                if timeout_seconds <= 0:
                    failures.append("a later controller API call was unbounded")
                    break
            if "automatic rollback did not restore every changed controller" not in result.stdout:
                failures.append("the incomplete rollback was not reported")
        if failure_phase not in {"unstable", "wait", "stalled-job-request"}:
            waited_jobs = ["db-migrations-newfixture"]
            if fresh_failed_job != "db-migrations-newfixture":
                waited_jobs.append("rustfs-init-newfixture")
            for name in waited_jobs:
                if f"inspect job=job/{name}" not in log:
                    failures.append(f"deploy did not inspect exact rendered Job {name}")
        if expected_success and "rollout=verified sha=" not in result.stdout:
            failures.append("replayed release did not reach the verified rollout marker")
        if case == "stale-proxy" and "Ready Tailscale proxy pod does not match" not in result.stdout:
            failures.append("the stale Tailscale pod was not rejected by the rollout verification")

        if failures:
            print(f"Deploy release rollback test failed ({case}):", file=sys.stderr)
            for failure in failures:
                print(f"- {failure}", file=sys.stderr)
            print("kubectl and smoke log:", file=sys.stderr)
            print(log, file=sys.stderr, end="")
            print("deploy-release output:", file=sys.stderr)
            print(result.stdout, file=sys.stderr, end="")
            return failures

    return []


def main() -> int:
    cases = (
        ("early-statefulset", "statefulset/teagramd", "wait", None, None),
        ("early-deployment", "deployment/linkselector", "wait", None, None),
        ("smoke", "deployment/linkselector", "smoke", None, None),
        ("maintenance", "deployment/linkselector", "maintenance", None, None),
        ("stale-proxy", None, "proxy-image", None, None),
        ("cloudflared-count", None, "cloudflared", 2, None),
        ("unstable-baseline", None, "unstable", None, "deployment/linkselector"),
        ("failed-migration-retry", None, "success", None, None,
         "db-migrations-newfixture", None),
        ("failed-rustfs-retry", None, "success", None, None,
         "rustfs-init-newfixture", None),
        ("new-migration-failure", None, "job-failed", None, None,
         None, "db-migrations-newfixture"),
        ("proxy-api-recovery", None, "job-failed", None, None,
         None, "db-migrations-newfixture"),
        ("job-api-recovery", None, "job-failed", None, None,
         None, "db-migrations-newfixture"),
        ("lost-proxy-delete-response", None, "job-failed", None, None,
         None, "db-migrations-newfixture"),
        ("lost-deployment-undo-response", "deployment/linklanding", "wait", None, None),
        ("stalled-job-request", None, "stalled-job-request", None, None),
        ("stalled-rollback-request", None, "job-failed", None, None,
         None, "db-migrations-newfixture"),
        ("expired-retry-window", None, "job-failed", None, None,
         None, "db-migrations-newfixture"),
        ("rollback-deadline-resets", None, "job-failed", None, None,
         None, "db-migrations-newfixture"),
        ("slow-rollout", None, "success", None, None),
        ("proxy-verification-skipped", None, "success", None, None),
    )
    failures: list[str] = []
    for case in cases:
        failures.extend(run_case(*case))
    if failures:
        return 1
    print(
        "Deploy release rollback tests passed "
        f"({len(cases)} rollout, rollback, and Job retry cases)"
    )
    return 0


if __name__ == "__main__":
    if "DEPLOY_RELEASE_TEST_STATE" in os.environ:
        command = Path(sys.argv[0]).name
        raise SystemExit(mock_kubectl() if command == "kubectl" else mock_external_command())
    raise SystemExit(main())
