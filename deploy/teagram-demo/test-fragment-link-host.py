#!/usr/bin/env python3
"""Check safe migration of existing demo environment files."""

from __future__ import annotations

import pathlib
import subprocess
import sys
import tempfile


SCRIPT_DIR = pathlib.Path(__file__).resolve().parent
MIGRATOR = SCRIPT_DIR / "update-fragment-link-host.py"
COMMON = SCRIPT_DIR / "demo-common.sh"
HOST_ASSIGNMENT = "TG_FRAGMENT_LINK_HOST=demo.teagram.io"


def run_migrator(path: pathlib.Path) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [sys.executable, str(MIGRATOR), str(path)],
        check=False,
        capture_output=True,
        text=True,
    )


def require_env(target: str, path: pathlib.Path) -> subprocess.CompletedProcess[str]:
    script = r"""
set -Eeuo pipefail
export DEMO_DEPLOY_TARGET="$1"
source "$2"
DEMO_ENV_FILE=$3
demo_prepare_runtime_secret_access() { :; }
demo_ensure_qa_bypass_token() { :; }
python3() {
  if [[ ${1:-} == "$DEMO_SCRIPT_DIR/validate-env.py" ]]; then
    local env_file
    if [[ ${2:-} == --lima ]]; then env_file=$3; else env_file=$2; fi
    command grep -Fqx -- 'TG_FRAGMENT_LINK_HOST=demo.teagram.io' "$env_file" || {
      printf 'fragment-link host was missing when validation ran\n' >&2
      return 1
    }
    return 0
  fi
  command python3 "$@"
}
demo_require_env
"""
    return subprocess.run(
        ["bash", "-c", script, "demo-require-env-test", target, str(COMMON), str(path)],
        check=False,
        capture_output=True,
        text=True,
    )


def main() -> None:
    with tempfile.TemporaryDirectory(prefix="fragment-link-host-test-") as temporary:
        root = pathlib.Path(temporary)
        for target, contents in (
            (
                "charlie",
                "TG_WEBSOCKET_ALLOWED_ORIGINS=https://web.teagram.io\n"
                "TEAGRAM_DEMO_TURNSTILE_SITE_KEY=fixture-secret\n",
            ),
            ("lima", "POSTGRES_PASSWORD=" + "a" * 64 + "\n"),
        ):
            env_file = root / f"{target}.env"
            env_file.write_text(contents, encoding="utf-8")
            env_file.chmod(0o600)
            result = require_env(target, env_file)
            if result.returncode != 0:
                raise SystemExit(f"{target} demo_require_env did not migrate an existing env file: {result.stderr}")
            migrated = env_file.read_text(encoding="utf-8")
            if migrated.count(HOST_ASSIGNMENT + "\n") != 1:
                raise SystemExit(f"{target} env migration did not insert exactly one fragment-link host")
            if "fixture-secret" in result.stdout or "fixture-secret" in result.stderr:
                raise SystemExit("demo env migration exposed a secret")

        existing = root / "existing.env"
        existing.write_text(HOST_ASSIGNMENT + "\nTG_OTHER=value\n", encoding="utf-8")
        existing.chmod(0o600)
        before = existing.read_bytes()
        unchanged = run_migrator(existing)
        if unchanged.returncode != 0 or existing.read_bytes() != before:
            raise SystemExit("fragment-link host migration was not idempotent")

        for name, contents in (
            ("wrong-host.env", "TG_FRAGMENT_LINK_HOST=server.teagram.io\n"),
            ("duplicate-host.env", HOST_ASSIGNMENT + "\n" + HOST_ASSIGNMENT + "\n"),
        ):
            env_file = root / name
            env_file.write_text(contents, encoding="utf-8")
            env_file.chmod(0o600)
            before = env_file.read_bytes()
            rejected = run_migrator(env_file)
            if rejected.returncode == 0 or env_file.read_bytes() != before:
                raise SystemExit(f"fragment-link host migration rewrote unsafe {name}")

        unsafe_mode = root / "unsafe-mode.env"
        unsafe_mode.write_text("TG_OTHER=value\n", encoding="utf-8")
        unsafe_mode.chmod(0o644)
        rejected_mode = run_migrator(unsafe_mode)
        if rejected_mode.returncode == 0 or unsafe_mode.read_text(encoding="utf-8") != "TG_OTHER=value\n":
            raise SystemExit("fragment-link host migration accepted an environment file with unsafe permissions")

        target_file = root / "target.env"
        target_file.write_text("TG_OTHER=value\n", encoding="utf-8")
        target_file.chmod(0o600)
        symlink = root / "symlink.env"
        symlink.symlink_to(target_file)
        rejected_symlink = run_migrator(symlink)
        if rejected_symlink.returncode == 0 or target_file.read_text(encoding="utf-8") != "TG_OTHER=value\n":
            raise SystemExit("fragment-link host migration followed a symlink")

    print("demo fragment-link host migration passed")


if __name__ == "__main__":
    main()
