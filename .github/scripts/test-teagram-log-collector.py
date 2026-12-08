#!/usr/bin/env python3
"""Checks the teagramd log collector against its security criteria.

Static checks read the reviewed manifests. Runtime checks run the rendered
Fluent Bit config in a locked-down container, twice:

- stdout run: the Loki output is replaced by stdout, and a control run without
  the login-code filter proves that the filter is what drops the record.
- Loki run: the real Loki output pushes to a local stand-in on a private Docker
  network. The test checks the push path, the four stream labels, delivery of
  the ordinary line, and the absence of the login-code line.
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
# Stand-in for Loki's push endpoint, pulled from its upstream registry and pinned by
# upstream digest.
STANDIN_IMAGE = (
    "docker.io/library/python:3.13-alpine@sha256:"
    "758d04216452bb905dc25d2c34792b88c111eb4306b754a4cabb655293fca8a5"
)
LOKI_ADDRESS = "100.95.160.70"
LOKI_PUSH_PATH = "/loki/api/v1/push"
EXPECTED_STREAM = {
    "cluster": "teagram-k3s",
    "namespace": "teagram",
    "pod": "teagramd-0",
    "container": "teagramd",
}
LOGIN_LINE = 'time=2026-12-08T10:00:00.000Z level=INFO msg="login code issued" phone=+15551234567 code=123456'
ORDINARY_LINE = 'time=2026-12-08T10:00:01.000Z level=INFO msg="request served" path=/apiws'
FILTERED_LINE = "PGPASSWORD=hunter2 migration"
OTHER_POD_LINE = "other pod line"
RESTORE_POD_LINE = "restore pod line"

# Accepts each POST on any path, prints it as "PUSH <path> <json-body>", and
# answers 204 like Loki. Chunked bodies are read by their size lines.
LOKI_STANDIN_CODE = r'''
import http.server
class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        if self.headers.get("Transfer-Encoding", "").lower() == "chunked":
            body = b""
            while True:
                size = int(self.rfile.readline().strip(), 16)
                if size == 0:
                    self.rfile.readline()
                    break
                body += self.rfile.read(size)
                self.rfile.readline()
        else:
            body = self.rfile.read(int(self.headers.get("Content-Length", 0) or 0))
        print("PUSH " + self.path + " " + body.decode("utf-8", "replace").replace("\n", " "), flush=True)
        self.send_response(204)
        self.end_headers()
    def log_message(self, *args):
        pass
http.server.ThreadingHTTPServer(("0.0.0.0", 3100), Handler).serve_forever()
'''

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
    check("ingress: []" in manifest and f"{LOKI_ADDRESS}/32" in manifest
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
    check(f"Host                     {LOKI_ADDRESS}" in conf and "Uri                      "
          + LOKI_PUSH_PATH in conf, "Loki output pushes to the reviewed host and path")


def manifest_order_checks():
    rendered = subprocess.run([sys.executable, str(DIR / "render-config.py")],
                              capture_output=True, text=True, check=True).stdout
    check("__CONFIG_SHA256__" not in rendered and "checksum/config: " in rendered,
          "rendered DaemonSet carries a config checksum")
    check(rendered.index("kind: ConfigMap") < rendered.index("kind: DaemonSet"),
          "ConfigMap is rendered before the DaemonSet, so it is applied first")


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


def build_image(conf_text, pods_dir, tag):
    """Bake the config and sample logs into an image, because docker cp cannot
    write into a read-only root. The config is copied verbatim."""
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
        docker("build", "--quiet", "--tag", tag, ctx)


def create_collector(name, tag, network=None):
    """Create the collector with the shipped securityContext: read-only root,
    all capabilities dropped except DAC_READ_SEARCH, tmpfs for /tmp and the buffer."""
    args = ["create", "--name", name,
            "--read-only", "--cap-drop=ALL", "--cap-add=DAC_READ_SEARCH",
            "--tmpfs", "/tmp", "--tmpfs", "/var/lib/teagram-log-collector",
            "--entrypoint", "/fluent-bit/bin/fluent-bit", tag,
            "-c", "/fluent-bit/etc/fluent-bit.conf"]
    if network:
        args[1:1] = ["--network", network]
    docker(*args)


def run_fluent_bit(conf_text, pods_dir, expected_marker):
    """Run the stdout config and return stdout once the marker is shipped."""
    name = f"teagram-log-collector-test-{time.time_ns()}"
    tag = name
    try:
        build_image(conf_text, pods_dir, tag)
        create_collector(name, tag)
        docker("start", name)
        deadline = time.time() + 90
        while time.time() < deadline:
            # Match the decoded record, not the raw stdout: JSON escapes quotes.
            if any(expected_marker in r.get("log", "") for r in records(docker("logs", name))):
                break
            time.sleep(2)
        time.sleep(6)
        return docker("logs", name)
    finally:
        subprocess.run(["docker", "rm", "-f", name], capture_output=True)
        subprocess.run(["docker", "rmi", "-f", tag], capture_output=True)


def run_against_loki(conf_text, pods_dir):
    """Run the real Loki output against a local stand-in on a private network.

    Returns the stand-in's log of pushes, one "PUSH <path> <json>" line each.
    """
    stamp = time.time_ns()
    net = f"teagram-log-collector-net-{stamp}"
    standin = f"teagram-log-collector-loki-{stamp}"
    name = f"teagram-log-collector-loki-test-{stamp}"
    tag = name
    loki_conf, replaced = re.subn(
        rf"(\n\s+Host\s+){re.escape(LOKI_ADDRESS)}", rf"\g<1>{standin}", conf_text)
    if replaced != 1:
        raise RuntimeError("expected exactly one Loki Host line to redirect to the stand-in")
    try:
        docker("network", "create", net)
        docker("run", "--detach", "--name", standin, "--network", net,
               STANDIN_IMAGE, "python3", "-u", "-c", LOKI_STANDIN_CODE)
        build_image(loki_conf, pods_dir, tag)
        create_collector(name, tag, network=net)
        docker("start", name)
        deadline = time.time() + 90
        while time.time() < deadline:
            if "PUSH " in docker("logs", standin) and ORDINARY_LINE_TEXT in docker("logs", standin):
                break
            time.sleep(2)
        time.sleep(6)
        return docker("logs", standin)
    finally:
        for cmd in (["rm", "-f", name], ["rm", "-f", standin], ["network", "rm", net],
                    ["rmi", "-f", tag]):
            subprocess.run(["docker", *cmd], capture_output=True)


ORDINARY_LINE_TEXT = "request served"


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
                              pods, ORDINARY_LINE_TEXT)
        control = run_fluent_bit(render_stdout_config(conf_text, drop_login_filter=True),
                                 pods, "login code issued")
        loki_log = run_against_loki(conf_text, pods)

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

    pushes = []
    for line in loki_log.splitlines():
        if line.startswith("PUSH "):
            path, _, body = line[5:].partition(" ")
            try:
                pushes.append((path, json.loads(body)))
            except json.JSONDecodeError:
                pushes.append((path, None))
    check(bool(pushes), "the Loki output pushed to the stand-in")
    check(all(path == LOKI_PUSH_PATH for path, _ in pushes),
          f"every push uses the Loki push path {LOKI_PUSH_PATH}")
    streams = [s for _, body in pushes if body for s in body.get("streams", [])]
    check(any(s.get("stream") == EXPECTED_STREAM for s in streams),
          "the stream carries exactly the four labels cluster, namespace, pod and container")
    values = [v[1] for s in streams for v in s.get("values", [])]
    check(any(ORDINARY_LINE_TEXT in v for v in values),
          "the ordinary line is delivered to Loki")
    check(not any("login code issued" in v or "123456" in v or "+15551234567" in v
                  for v in values),
          "the login-code line never reaches Loki")
    check(not any(OTHER_POD_LINE in v or RESTORE_POD_LINE in v or "hunter2" in v for v in values),
          "no other pod's line reaches Loki")


def main():
    static_checks()
    manifest_order_checks()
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
