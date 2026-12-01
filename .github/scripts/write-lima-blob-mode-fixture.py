#!/usr/bin/env python3
"""Write a production-schema initial-local blob-mode fixture for Lima CI."""

from __future__ import annotations

import argparse
import importlib.util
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


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--checkout", type=pathlib.Path, required=True)
    parser.add_argument("--blob-volume", required=True)
    args = parser.parse_args()

    checkout = args.checkout.resolve(strict=True)
    fixture_root = checkout.parent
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
    fixture.volume = args.blob_volume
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
    print("blob_mode=valid outcome=initial-local backend=local")


if __name__ == "__main__":
    main()
