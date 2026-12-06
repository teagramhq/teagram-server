#!/usr/bin/env python3
"""Exercise QA bypass token rotation with private temporary fixtures."""

from __future__ import annotations

import importlib.util
import os
import pathlib
import re
import shlex
import shutil
import stat
import subprocess
import sys
import tempfile
import textwrap
import unittest


SCRIPT_DIR = pathlib.Path(__file__).resolve().parent
SCRIPT = SCRIPT_DIR / "rotate-qa-bypass-token.py"
SPEC = importlib.util.spec_from_file_location("rotate_qa_bypass_token", SCRIPT)
assert SPEC is not None and SPEC.loader is not None
ROTATION = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(ROTATION)


@unittest.skipUnless(os.geteuid() == 0, "fixture ownership checks require root")
class RotateQABypassTokenTests(unittest.TestCase):
    def setUp(self) -> None:
        self.temporary = tempfile.TemporaryDirectory(prefix="teagram-qa-bypass-rotation-")
        self.addCleanup(self.temporary.cleanup)
        self.root = pathlib.Path(self.temporary.name)
        self.secret_dir = self.root / "secrets"
        self.secret_dir.mkdir(mode=0o700)
        self.backup_dir = self.root / "backups" / "qa-bypass"
        self.backup_dir.parent.mkdir(mode=0o755)
        for path, mode in ((self.root, 0o700), (self.secret_dir, 0o700), (self.backup_dir.parent, 0o755)):
            os.chown(path, 0, 0)
            os.chmod(path, mode)
        self.token_file = self.secret_dir / "turnstile-qa-bypass-token"
        self.siteverify_file = self.secret_dir / "turnstile-secret-key"
        self.env_file = self.root / ".env"
        self.old_token = "old-demo-bypass-token-that-is-long-enough"
        self.siteverify_secret = "b" * 64
        self.site_key = "demo-turnstile-site-key-that-is-long-enough"
        self._write_runtime_secret(self.token_file, self.old_token)
        self._write_runtime_secret(self.siteverify_file, self.siteverify_secret)
        self.env_file.write_text(
            f"TEAGRAM_DEMO_TURNSTILE_SITE_KEY={self.site_key}\n", encoding="utf-8"
        )
        os.chown(self.env_file, 0, 0)
        os.chmod(self.env_file, 0o600)

    @staticmethod
    def _write_runtime_secret(path: pathlib.Path, value: str) -> None:
        path.write_text(f"{value}\n", encoding="ascii")
        os.chown(path, 0, 65532)
        os.chmod(path, 0o440)

    def _rotate(self) -> tuple[pathlib.Path, int]:
        return ROTATION.rotate_token(
            self.secret_dir,
            self.token_file,
            self.siteverify_file,
            self.env_file,
            self.backup_dir,
        )

    def test_rotates_secret_and_preserves_a_root_only_snapshot(self) -> None:
        backup, length = self._rotate()
        new_token = self.token_file.read_text(encoding="ascii").strip()
        self.assertEqual(length, 64)
        self.assertRegex(new_token, re.compile(r"[0-9a-f]{64}\Z"))
        self.assertNotEqual(new_token, self.old_token)
        self.assertEqual(backup.read_text(encoding="ascii"), f"{self.old_token}\n")
        backup_stat = backup.stat()
        self.assertEqual(
            (backup_stat.st_uid, backup_stat.st_gid, stat.S_IMODE(backup_stat.st_mode)),
            (0, 0, 0o600),
        )
        token_stat = self.token_file.stat()
        self.assertEqual(
            (token_stat.st_uid, token_stat.st_gid, stat.S_IMODE(token_stat.st_mode)),
            (0, 65532, 0o440),
        )

    def test_rejects_an_insecure_current_token_without_changing_it(self) -> None:
        os.chmod(self.token_file, 0o644)
        with self.assertRaises(ROTATION.RotationError):
            self._rotate()
        self.assertEqual(self.token_file.read_text(encoding="ascii"), f"{self.old_token}\n")

    def test_rejects_reuse_of_the_siteverify_secret(self) -> None:
        self._write_runtime_secret(self.token_file, self.siteverify_secret)
        with self.assertRaises(ROTATION.RotationError):
            self._rotate()
        self.assertEqual(self.token_file.read_text(encoding="ascii"), f"{self.siteverify_secret}\n")


class RotateQABypassOperationTests(unittest.TestCase):
    def setUp(self) -> None:
        self.temporary = tempfile.TemporaryDirectory(prefix="teagram-qa-bypass-operation-")
        self.addCleanup(self.temporary.cleanup)
        self.root = pathlib.Path(self.temporary.name)
        self.repo = self.root / "demo"
        self.repo.mkdir()
        (self.repo / ".git").mkdir()
        (self.repo / ".state" / "teagram-demo").mkdir(parents=True)
        demo_dir = self.repo / "deploy" / "teagram-demo"
        (demo_dir / "nginx-config").mkdir(parents=True)
        (demo_dir / "ops").mkdir(parents=True)
        tracked_files = (
            "deploy/teagram-demo/demo-common.sh",
            "docker-compose.yml",
            "deploy/teagram-demo/nginx-config/nginx.conf",
            "deploy/teagram-demo/nginx-config/demo-common-locations.conf",
            "deploy/teagram-demo/nginx-tailnet.conf",
            "deploy/teagram-demo/ops/install-demo-egress-input-firewall.sh",
            "deploy/teagram-demo/validate-env.py",
            "deploy/teagram-demo/rotate-qa-bypass-token.py",
        )
        for relative_path in tracked_files:
            path = self.repo / relative_path
            path.parent.mkdir(parents=True, exist_ok=True)
            path.touch()
        (demo_dir / ".env").touch()
        (demo_dir / "seed-demo.sh").write_text(
            '#!/usr/bin/env bash\nprintf "siteverify %s\\n" "$*" >> "$TEST_CALLS"\n',
            encoding="utf-8",
        )
        (demo_dir / "seed-demo.sh").chmod(0o700)
        firewall = demo_dir / "ops" / "install-demo-egress-input-firewall.sh"
        firewall.write_text('#!/usr/bin/env bash\n[[ "${1:-}" == check ]]\n', encoding="utf-8")
        firewall.chmod(0o700)
        (demo_dir / "smoke.py").write_text(
            'from pathlib import Path\nimport os\nPath(os.environ["TEST_CALLS"]).open("a").write("smoke\\n")\n'
            'raise SystemExit(1 if os.environ.get("FIXTURE_FAIL_SMOKE") == "1" else 0)\n',
            encoding="utf-8",
        )

        operation_path = SCRIPT_DIR / "ops" / "rotate-turnstile-qa-bypass-token.sh"
        operation = operation_path.read_text(encoding="utf-8")
        repo_assignment = "readonly REPO=/opt/teagram-demo"
        self.assertEqual(operation.count(repo_assignment), 1)
        operation = operation.replace(repo_assignment, f"readonly REPO={shlex.quote(str(self.repo))}")
        root_guard = '[[ "$EUID" -eq 0 ]] || fail \'operation must run as root\''
        self.assertEqual(operation.count(root_guard), 1)
        operation = operation.replace(root_guard, ": # bypassed only in this private fixture copy")
        self.operation = self.root / "rotate-operation.sh"
        self.operation.write_text(operation, encoding="utf-8")
        self.operation.chmod(0o700)

        self.fake_bin = self.root / "bin"
        self.fake_bin.mkdir()
        self.calls = self.root / "calls"
        self.current_container = self.root / "current-container"
        self.current_container.write_text("old-container\n", encoding="ascii")
        self.token_file = self.root / "installed-token"
        self.old_token = "compromised-demo-token-fixture"
        self.new_token = "f" * 64
        self.token_file.write_text(f"{self.old_token}\n", encoding="ascii")
        self.rotation_ran = self.root / "rotation-ran"

        self._write_executable(
            "git",
            r"""#!/usr/bin/env bash
set -euo pipefail
if [[ ${1:-} == --no-optional-locks ]]; then shift; fi
if [[ ${1:-} == -C ]]; then shift 2; fi
case ${1:-} in
  merge-base) [[ ${FIXTURE_FAIL_MERGE_BASE:-0} != 1 ]] ;;
  diff) exit 0 ;;
  rev-parse) printf '%040d\n' 1 ;;
  hash-object)
    case ${2:-} in
      */demo-common.sh) [[ ${FIXTURE_SOURCE_DRIFT:-0} != 1 ]] || { printf '%040d\n' 2; exit 0; } ;;
      */rotate-qa-bypass-token.py) [[ ${FIXTURE_ROTATOR_IDENTITY_MISMATCH:-0} != 1 ]] || { printf '%040d\n' 2; exit 0; } ;;
    esac
    printf '%040d\n' 1
    ;;
  show) printf 'fixture rotator\n' ;;
  *) exit 90 ;;
esac
""",
        )
        self._write_executable(
            "python3",
            r"""#!/usr/bin/env bash
set -euo pipefail
case ${1##*/} in
  validate-env.py) exit 0 ;;
  rotate-qa-bypass-token.py)
    : > "$2"
    chmod 0600 "$2"
    printf '%s\n' "$TEST_NEW_TOKEN" > "$TEST_TOKEN_FILE"
    : > "$TEST_ROTATION_RAN"
    [[ ${FIXTURE_FAIL_ROTATOR:-0} != 1 ]] || exit 1
    printf '%s\n' 'rotation=pass token_length=64 snapshot=/var/backups/teagram-demo-turnstile-qa-bypass/turnstile-qa-bypass-token.fixture.abcdef01'
    ;;
  smoke.py)
    printf '%s\n' smoke >> "$TEST_CALLS"
    [[ ${FIXTURE_FAIL_SMOKE:-0} != 1 ]]
    ;;
  *) exit 91 ;;
esac
""",
        )
        self._write_executable(
            "docker",
            r"""#!/usr/bin/env bash
set -euo pipefail
log() { printf '%s\n' "$*" >> "$TEST_CALLS"; }
case ${1:-} in
  image) printf '%s\n' 'sha256:fixture-image' ;;
  inspect)
    case ${3:-} in
      '{{.Image}}') printf '%s\n' 'sha256:fixture-image' ;;
      '{{json .Config.Env}}') printf '%s\n' '["TG_TURNSTILE_QA_BYPASS_TOKEN_FILE=/run/secrets/teagram_demo_turnstile_qa_bypass"]' ;;
      *) exit 92 ;;
    esac
    ;;
  ps) cat "$TEST_CURRENT_CONTAINER" ;;
  stop)
    log docker-stop
    [[ ${FIXTURE_FAIL_DOCKER_STOP:-0} != 1 ]] || exit 1
    : > "$TEST_CURRENT_CONTAINER"
    ;;
  kill)
    log docker-kill
    [[ ${FIXTURE_FAIL_DOCKER_KILL:-0} != 1 ]] || exit 1
    : > "$TEST_CURRENT_CONTAINER"
    ;;
  *) exit 93 ;;
esac
""",
        )
        (demo_dir / "demo-common.sh").write_text(
            f"source {shlex.quote(str(self.fake_bin / 'common.sh'))}\n", encoding="utf-8"
        )
        self._write_executable(
            "common.sh",
            textwrap.dedent(
                r"""#!/usr/bin/env bash
DEMO_ENV_FILE="$REPO/deploy/teagram-demo/.env"
DEMO_CLIENT_CONFIG="$REPO/.state/teagram-demo/client-config"
demo_active_server() { printf '%s\n' teagramd; }
demo_active_image_ref() { printf '%s\n' demo:fixture; }
demo_capture_tailnet_listener_state() { printf '%s\n' false; }
demo_render_config() {
  cat > "$1" <<'JSON'
{"services":{"teagramd":{"environment":{"TG_TURNSTILE_QA_BYPASS_TOKEN_FILE":"/run/secrets/teagram_demo_turnstile_qa_bypass"}}},"secrets":{"teagram_demo_turnstile_qa_bypass":{"file":"/var/lib/teagram-demo/secrets/turnstile-qa-bypass-token"}}}
JSON
}
demo_compose() {
  case ${1:-} in
    ps)
      if [[ ${2:-} == -q || ${2:-} == --status ]]; then cat "$TEST_CURRENT_CONTAINER"; fi
      ;;
    up)
      if [[ " $* " == *" teagramd "* ]]; then
        printf '%s\n' compose-up-server >> "$TEST_CALLS"
        [[ ${FIXTURE_FAIL_UP:-0} != 1 ]] || return 1
        printf '%s\n' new-container > "$TEST_CURRENT_CONTAINER"
      else
        printf '%s\n' compose-up-edge >> "$TEST_CALLS"
        [[ ${FIXTURE_FAIL_EDGE:-0} != 1 ]]
      fi
      ;;
    stop)
      service=${*: -1}
      printf 'compose-stop-%s\n' "$service" >> "$TEST_CALLS"
      [[ ${FIXTURE_FAIL_COMPOSE_STOP:-0} != 1 ]] || return 1
      [[ "$service" != teagramd ]] || : > "$TEST_CURRENT_CONTAINER"
      ;;
    *) return 94 ;;
  esac
}
demo_tailnet_compose() { return 0; }
"""
            ),
        )

    def _write_executable(self, name: str, content: str) -> None:
        path = self.fake_bin / name
        path.write_text(content, encoding="utf-8")
        path.chmod(0o700)

    def _run_operation(self, **flags: str) -> subprocess.CompletedProcess[str]:
        environment = os.environ.copy()
        environment.update(
            {
                "PATH": f"{self.fake_bin}{os.pathsep}{environment['PATH']}",
                "OPS_SHA": "a" * 40,
                "OPS_NAME": "rotate-turnstile-qa-bypass-token",
                "TEST_CALLS": str(self.calls),
                "TEST_CURRENT_CONTAINER": str(self.current_container),
                "TEST_TOKEN_FILE": str(self.token_file),
                "TEST_NEW_TOKEN": self.new_token,
                "TEST_ROTATION_RAN": str(self.rotation_ran),
            }
        )
        environment.update(flags)
        return subprocess.run(
            ["/bin/bash", str(self.operation)],
            check=False,
            capture_output=True,
            text=True,
            env=environment,
            timeout=20,
        )

    def _assert_failed_closed(self, result: subprocess.CompletedProcess[str]) -> None:
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue(self.rotation_ran.is_file())
        self.assertEqual(self.token_file.read_text(encoding="ascii"), f"{self.new_token}\n")
        self.assertEqual(self.current_container.read_text(encoding="ascii"), "")
        self.assertNotIn(self.old_token, result.stdout + result.stderr)
        self.assertNotIn(self.new_token, result.stdout + result.stderr)

    def test_source_drift_rejects_before_rotation(self) -> None:
        result = self._run_operation(FIXTURE_SOURCE_DRIFT="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(self.rotation_ran.exists())

    def test_successful_rotation_restarts_direct_server_and_checks_siteverify(self) -> None:
        result = self._run_operation()
        self.assertEqual(result.returncode, 0, result.stderr)
        calls = self.calls.read_text(encoding="utf-8").splitlines()
        self.assertLess(calls.index("compose-stop-edge"), calls.index("compose-up-server"))
        self.assertIn("siteverify --verify-turnstile --endpoint teagramd:2443", calls)
        self.assertLess(calls.index("compose-up-server"), calls.index("compose-up-edge"))
        self.assertEqual(calls[-1], "smoke")
        self.assertIn("siteverify=pass", result.stdout)
        self.assertNotIn(self.old_token, result.stdout + result.stderr)
        self.assertNotIn(self.new_token, result.stdout + result.stderr)

    def test_health_failure_stops_server_without_restoring_old_token(self) -> None:
        result = self._run_operation(FIXTURE_FAIL_UP="1")
        self._assert_failed_closed(result)
        self.assertIn("server and public edges stopped", result.stderr)

    def test_siteverify_failure_stops_server_without_restoring_old_token(self) -> None:
        self._write_executable(
            "seed-demo.sh",
            "#!/usr/bin/env bash\nprintf '%s\\n' siteverify >> \"$TEST_CALLS\"\nexit 1\n",
        )
        demo_dir = self.repo / "deploy" / "teagram-demo"
        shutil.copyfile(self.fake_bin / "seed-demo.sh", demo_dir / "seed-demo.sh")
        (demo_dir / "seed-demo.sh").chmod(0o700)
        result = self._run_operation()
        self._assert_failed_closed(result)

    def test_server_stop_falls_back_to_container_stop_and_kill(self) -> None:
        result = self._run_operation(
            FIXTURE_FAIL_UP="1",
            FIXTURE_FAIL_COMPOSE_STOP="1",
            FIXTURE_FAIL_DOCKER_STOP="1",
        )
        self._assert_failed_closed(result)
        calls = self.calls.read_text(encoding="utf-8").splitlines()
        self.assertIn("docker-stop", calls)
        self.assertIn("docker-kill", calls)


if __name__ == "__main__":
    unittest.main()
