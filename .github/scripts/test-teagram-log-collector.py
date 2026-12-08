#!/usr/bin/env python3
"""Checks the teagramd log collector against its security criteria.

Static checks read the reviewed manifests. Runtime checks run the rendered
Fluent Bit config in a container over sample pod logs, with the Loki output
replaced by stdout. The control run removes only the login-code filter, so it
proves the filter is what drops the record.
"""

import json
import pathlib
import re
import shutil
import subprocess
import sys
import tempfile
import time

REPO = pathlib.Path(__file__).resolve().parents[2]
DIR = REPO / "deploy/k8s/log-collector"
IMAGE = (
    "cr.fluentbit.io/fluent/fluent-bit:5.2.1@sha256:"
    "8db4e4fc1009fd6dabac7e6a3366ad006ca0c3a140ea938db79044d52964943d"
)
LOKI_CIDR = "100.95.160.70/32"
LOGIN_LINE = 'time=2026-12-08T10:00:00.000Z level=INFO msg="login code issued" phone=+15551234567 code=123456'
ORDINARY_LINE = 'time=2026-12-08T10:00:01.000Z level=INFO msg="request served" path=/apiws'
FILTERED_LINE = "PGPASSWORD=hunter2 migration"
OTHER_POD_LINE = "other pod line"
RESTORE_POD_LINE = "restore pod line"

failures = []


def check(condition, message):
    if condition:
        print(f"ok   {message}")
    else:
        print(f"FAIL {message}")
        failures.append(message)


def read(name):
    return (DIR / name).read_text(encoding="utf-8")


def static_checks():
    manifest = read("collector.yaml")
    conf = read("fluent-bit.conf")
    parsers = read("parsers.conf")

    check(manifest.count("automountServiceAccountToken: false") == 2,
          "ServiceAccount and pod both disable the API token")
    check("kind: Role" not in manifest and "kind: ClusterRole" not in manifest
          and "RoleBinding" not in manifest,
          "no Role, ClusterRole or binding is created")
    check("privileged: true" not in manifest and "privileged: false" in manifest,
          "container is not privileged")
    for flag in ("hostNetwork: true", "hostPID: true", "hostIPC: true"):
        check(flag not in manifest, f"{flag} is absent")
    check(manifest.count("allowPrivilegeEscalation: false") == 1,
          "privilege escalation is disabled")
    check("readOnlyRootFilesystem: true" in manifest, "root filesystem is read-only")
    check(re.search(r"drop:\n\s+- ALL", manifest) is not None, "all capabilities dropped")
    check(re.findall(r"hostPath:\n\s+path: (\S+)", manifest) == [
        "/var/log/pods", "/var/lib/teagram-log-collector"],
          "hostPaths are exactly /var/log/pods and the buffer directory")
    check(re.search(r"name: pod-logs\n\s+mountPath: /var/log/pods\n\s+readOnly: true", manifest)
          is not None, "/var/log/pods is mounted read-only")
    check(IMAGE in manifest, "image is pinned by upstream digest")
    check("/var/log/containers" not in conf + manifest and "/var/log/pods/*" not in conf,
          "no /var/log/containers or /var/log/pods/* glob")
    check(
        "pod-security.kubernetes.io/enforce: privileged" in manifest
        and "kind: Namespace" in manifest,
        "collector namespace takes the lowest level that admits hostPath",
    )
    check("ingress: []" in manifest and LOKI_CIDR in manifest
          and "port: 3100" in manifest and "port: 53" not in manifest,
          "NetworkPolicy denies ingress and allows only the Loki egress, no DNS")
    check("HTTP_Server               off" in conf, "Fluent Bit HTTP server is off")
    check("Path             /var/log/pods/teagram_teagramd-[0-9]_*/teagramd/*.log" in conf,
          "tail reads only the teagramd main container files")
    check("Name    grep" in conf, "a grep filter is present")
    check('Exclude log msg="login code issued"' in conf, "login-code exclusion is present")
    grep_at = conf.index("Name    grep")
    output_at = conf.index("[OUTPUT]")
    check(grep_at < output_at, "login-code filter runs before the Loki output")
    check("Labels                   cluster=teagram-k3s, namespace=$namespace, "
          "pod=$pod, container=$container" in conf,
          "labels are exactly cluster, namespace, pod and container")
    check("Rate     200" in conf and "Mem_Buf_Limit    16MB" in conf
          and "storage.total_limit_size 512M" in conf,
          "throttle, memory buffer and disk buffer limits are set")
    check("(?<namespace>teagram)_(?<pod>teagramd-[0-9]+)_[^/]+/(?<container>teagramd)/" in parsers,
          "path parser accepts only teagram/teagramd-<ordinal>/teagramd")


def render_stdout_config(conf_text, drop_login_filter):
    """Return the rendered config with the Loki output replaced by stdout."""
    head = conf_text[: conf_text.index("[OUTPUT]")]
    if drop_login_filter:
        grep_block = '[FILTER]\n    Name    grep\n    Match   teagramd\n    Exclude log msg="login code issued"\n\n'
        if grep_block not in head:
            raise SystemExit("login-code filter block not found in config")
        head = head.replace(grep_block, "")
    return head + "[OUTPUT]\n    Name   stdout\n    Match  teagramd\n    Format json_lines\n"


def build_pod_tree(root):
    pods = root / "pods"
    (pods / "teagram_teagramd-0_1234abcd/teagramd").mkdir(parents=True)
    (pods / "teagram_teagramd-0_1234abcd/wait-for-database-migrations").mkdir(parents=True)
    (pods / "teagram_teagramd-identity-bootstrap-x_5678/teagramd").mkdir(parents=True)
    (pods / "teagram_teagramd-1-restore_9999/teagramd").mkdir(parents=True)
    cri = "2026-12-08T10:00:00.000000000Z stdout F "
    (pods / "teagram_teagramd-0_1234abcd/teagramd/0.log").write_text(
        cri + LOGIN_LINE + "\n" + cri + ORDINARY_LINE + "\n", encoding="utf-8")
    (pods / "teagram_teagramd-0_1234abcd/wait-for-database-migrations/0.log").write_text(
        cri + FILTERED_LINE + "\n", encoding="utf-8")
    (pods / "teagram_teagramd-identity-bootstrap-x_5678/teagramd/0.log").write_text(
        cri + OTHER_POD_LINE + "\n", encoding="utf-8")
    (pods / "teagram_teagramd-1-restore_9999/teagramd/0.log").write_text(
        cri + RESTORE_POD_LINE + "\n", encoding="utf-8")
    return pods


def docker(*args):
    """Run docker and raise with its stderr, so a CI failure shows the cause."""
    result = subprocess.run(["docker", *args], capture_output=True, text=True)
    if result.returncode != 0:
        raise RuntimeError(f"docker {args[0]} failed: {result.stderr.strip()}")
    return result.stdout


def run_fluent_bit(conf_text, pods_dir, expected_marker):
    """Run the config in a locked-down container and return stdout once the marker is shipped.

    The config and the sample logs are baked into a derived image, because docker
    cp cannot write into a read-only root. The container then runs with the
    shipped securityContext: read-only root, all capabilities dropped except
    DAC_READ_SEARCH, and tmpfs only for /tmp and the buffer directory. A missing
    capability or a write to / fails here, not on alpha.
    """
    name = f"teagram-log-collector-test-{time.time_ns()}"
    with tempfile.TemporaryDirectory() as ctx:
        ctx_path = pathlib.Path(ctx)
        (ctx_path / "fluent-bit.conf").write_text(conf_text, encoding="utf-8")
        shutil.copy(DIR / "parsers.conf", ctx_path / "parsers.conf")
        shutil.copytree(pods_dir, ctx_path / "pods")
        (ctx_path / "Dockerfile").write_text(
            f"FROM {IMAGE}\n"
            "COPY fluent-bit.conf parsers.conf /fluent-bit/etc/\n"
            "COPY pods /var/log/pods\n",
            encoding="utf-8",
        )
        tag = name
        try:
            docker("build", "--quiet", "--tag", tag, ctx)
            docker("create", "--name", name,
                   "--read-only", "--cap-drop=ALL", "--cap-add=DAC_READ_SEARCH",
                   "--tmpfs", "/tmp", "--tmpfs", "/var/lib/teagram-log-collector",
                   "--entrypoint", "/fluent-bit/bin/fluent-bit", tag,
                   "-c", "/fluent-bit/etc/fluent-bit.conf")
            docker("start", name)
            deadline = time.time() + 90
            while time.time() < deadline:
                # Match the decoded record, not the raw stdout: JSON escapes quotes.
                if any(expected_marker in r.get("log", "") for r in records(docker("logs", name))):
                    break
                time.sleep(2)
            # Let the flush finish so that dropped records really are absent.
            time.sleep(6)
            return docker("logs", name)
        finally:
            subprocess.run(["docker", "rm", "-f", name], capture_output=True)
            subprocess.run(["docker", "rmi", "-f", tag], capture_output=True)


def records(output):
    parsed = []
    for line in output.splitlines():
        if line.startswith("{"):
            try:
                parsed.append(json.loads(line))
            except json.JSONDecodeError:
                pass
    return parsed


def runtime_checks():
    conf_text = read("fluent-bit.conf")
    with tempfile.TemporaryDirectory() as tmp:
        pods = build_pod_tree(pathlib.Path(tmp))
        real = run_fluent_bit(render_stdout_config(conf_text, drop_login_filter=False),
                              pods, ORDINARY_LINE)
        control = run_fluent_bit(render_stdout_config(conf_text, drop_login_filter=True),
                                 pods, LOGIN_LINE)
    real_records = records(real)
    control_records = records(control)
    real_text = "\n".join(json.dumps(r) for r in real_records)

    ordinary = [r for r in real_records if ORDINARY_LINE in r.get("log", "")]
    check(len(ordinary) == 1, "an ordinary teagramd line passes the config")
    if ordinary:
        labels = {k: ordinary[0].get(k) for k in ("namespace", "pod", "container")}
        check(labels == {"namespace": "teagram", "pod": "teagramd-0", "container": "teagramd"},
              "labels come from the file path")
    check("login code issued" not in real_text and "123456" not in real_text
          and "+15551234567" not in real_text,
          "the login-code record is dropped before output")
    control_text = "\n".join(json.dumps(r) for r in control_records)
    check("login code issued" in control_text,
          "control run without the filter shows the login-code record (proof the filter acts)")
    check(FILTERED_LINE not in real_text and "hunter2" not in real_text,
          "init container log (wait-for-database-migrations) is never read")
    check(OTHER_POD_LINE not in real_text,
          "other pods and namespaces are never read")
    check(RESTORE_POD_LINE not in real_text,
          "a restore pod named teagramd-<n>-restore is never read")


def main():
    static_checks()
    if shutil.which("docker") is None:
        check(False, "docker is available for the runtime checks")
    else:
        runtime_checks()
    if failures:
        print(f"{len(failures)} check(s) failed")
        return 1
    print("all teagram log collector checks passed")
    return 0


if __name__ == "__main__":
    sys.exit(main())
