#!/usr/bin/env python3
"""Write a production-schema initial-local blob-mode fixture for Lima CI."""

from __future__ import annotations

import argparse
import importlib.util
import json
import os
import pathlib
import shutil
from unittest.mock import patch


def load_fixture_module(checkout: pathlib.Path):
    fixture_path = checkout / "deploy/teagram-demo/blob-mode/test-blob-mode-state.py"
    spec = importlib.util.spec_from_file_location("lima_blob_mode_fixture", fixture_path)
    if spec is None or spec.loader is None:
        raise SystemExit("could not load the blob-mode production fixture tests")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def rendered_blob_bind(compose_path: pathlib.Path, expected_source: pathlib.Path) -> str:
    try:
        compose = json.loads(compose_path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as error:
        raise SystemExit(f"could not read rendered Lima Compose config: {error}") from error
    services = compose.get("services") if isinstance(compose, dict) else None
    teagramd = services.get("teagramd") if isinstance(services, dict) else None
    mounts = teagramd.get("volumes") if isinstance(teagramd, dict) else None
    if not isinstance(mounts, list):
        raise SystemExit("rendered Lima Compose config has no teagramd mounts")
    blobs = [
        mount for mount in mounts
        if isinstance(mount, dict) and mount.get("target") == "/var/lib/teagramd-blobs"
    ]
    if len(blobs) != 1:
        raise SystemExit("rendered Lima Compose config must have exactly one teagramd blob mount")
    mount = blobs[0]
    source = mount.get("source")
    if (
        mount.get("type") != "bind"
        or not isinstance(source, str)
        or not source
        or not pathlib.Path(source).is_absolute()
        or pathlib.Path(source) != expected_source
        or mount.get("read_only") is True
    ):
        raise SystemExit(
            "rendered Lima teagramd blob mount mismatch: expected writable bind "
            f"source={expected_source} target=/var/lib/teagramd-blobs, got {mount!r}"
        )
    return source


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--checkout", type=pathlib.Path, required=True)
    parser.add_argument("--rendered-compose", type=pathlib.Path, required=True)
    parser.add_argument("--expected-blob-source", type=pathlib.Path, required=True)
    args = parser.parse_args()

    checkout = args.checkout.resolve(strict=True)
    fixture_root = checkout.parent
    blob_source = rendered_blob_bind(args.rendered_compose, args.expected_blob_source)
    if (
        (checkout / ".state/blob-mode").exists()
        or (checkout / ".state/teagram-demo/reports").exists()
        or (fixture_root / "reports").exists()
    ):
        raise SystemExit("Lima blob-mode fixture destination already contains state")

    fixture_module = load_fixture_module(checkout)
    fixture = fixture_module.BlobModeStateTests(
        "test_report_migration_preserves_surviving_authority"
    )
    fixture.setUp()
    # Keep the authority fixture tied to the real host source rendered by Lima.
    fixture.volume = blob_source
    state_dir, report_root, _lock_path = fixture.create_initial_authority(
        fixture_root,
        checkout_dir=checkout,
    )

    production_report_root = checkout / ".state/teagram-demo/reports"
    production_report_root.parent.mkdir(mode=0o755, parents=True, exist_ok=True)
    os.replace(report_root, production_report_root)

    blob_mode = fixture_module.blob_mode
    if os.geteuid() == 0:
        record = blob_mode.current_authority(state_dir, production_report_root)
    else:
        with patch.object(blob_mode, "file_stat", side_effect=fixture.allow_unowned_private_files):
            record = blob_mode.current_authority(state_dir, production_report_root)
    if record.get("outcome") != "initial-local" or record.get("backend") != {
        "kind": "local",
        "dir": blob_mode.BLOB_TARGET,
    }:
        raise SystemExit("production blob-mode reader rejected the Lima fixture")

    shutil.rmtree(fixture_root / "reports", ignore_errors=True)
    print(f"blob_mode=valid outcome=initial-local backend=local lima_blob_bind={blob_source}")


if __name__ == "__main__":
    main()
