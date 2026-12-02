#!/usr/bin/env python3
"""Write a production-schema initial-local blob-mode fixture for Lima CI."""

from __future__ import annotations

import argparse
import hashlib
import importlib.util
import json
import os
import pathlib
import shutil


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


def rendered_key_volume(compose_path: pathlib.Path) -> tuple[str, str]:
    try:
        compose = json.loads(compose_path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as error:
        raise SystemExit(f"could not read rendered Lima Compose config: {error}") from error
    services = compose.get("services") if isinstance(compose, dict) else None
    teagramd = services.get("teagramd") if isinstance(services, dict) else None
    mounts = teagramd.get("volumes") if isinstance(teagramd, dict) else None
    volumes = compose.get("volumes") if isinstance(compose, dict) else None
    if not isinstance(mounts, list) or not isinstance(volumes, dict):
        raise SystemExit("rendered Lima Compose config has no teagramd key-volume metadata")
    keys = [
        mount for mount in mounts
        if isinstance(mount, dict) and mount.get("target") == "/var/lib/teagramd"
    ]
    if len(keys) != 1:
        raise SystemExit("rendered Lima teagramd config must have exactly one key-volume mount")
    mount = keys[0]
    definition = volumes.get("tgkey")
    name = definition.get("name") if isinstance(definition, dict) else None
    source = mount.get("source")
    if (
        mount.get("type") != "volume"
        or source != "tgkey"
        or mount.get("read_only") is True
        or not isinstance(name, str)
        or not name
    ):
        raise SystemExit(f"rendered Lima teagramd key-volume mismatch: {mount!r}")
    return source, name


def rendered_authority_bind(compose_path: pathlib.Path, expected_source: pathlib.Path) -> str:
    try:
        compose = json.loads(compose_path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as error:
        raise SystemExit(f"could not read rendered Lima Compose config: {error}") from error
    services = compose.get("services") if isinstance(compose, dict) else None
    teagramd = services.get("teagramd") if isinstance(services, dict) else None
    mounts = teagramd.get("volumes") if isinstance(teagramd, dict) else None
    if not isinstance(mounts, list):
        raise SystemExit("rendered Lima Compose config has no teagramd mounts")
    authority_mounts = [
        mount for mount in mounts
        if isinstance(mount, dict) and mount.get("target") == "/run/teagramd/blob-mode"
    ]
    if len(authority_mounts) != 1:
        raise SystemExit(
            "rendered Lima Compose config must have exactly one teagramd mode.json mount"
        )
    mount = authority_mounts[0]
    source = mount.get("source")
    if (
        mount.get("type") != "bind"
        or not isinstance(source, str)
        or pathlib.Path(source) != expected_source
        or not pathlib.Path(source).is_absolute()
        or mount.get("read_only") is not True
    ):
        raise SystemExit(
            "rendered Lima teagramd mode.json mount mismatch: expected read-only bind "
            f"source={expected_source} target=/run/teagramd/blob-mode, got {mount!r}"
        )
    return source


def key_volume_metadata(path: pathlib.Path) -> dict[str, dict[str, str | int]]:
    try:
        lines = path.read_text(encoding="utf-8").splitlines()
    except OSError as error:
        raise SystemExit(f"could not read verified Lima key-volume metadata: {error}") from error
    if lines != ["65532:65532:700", "65532:65532:600"]:
        raise SystemExit("verified Lima key-volume metadata does not match the runtime owner")
    return {
        "directory": {"uid": 65532, "gid": 65532, "mode": "0700"},
        "server_key": {"uid": 65532, "gid": 65532, "mode": "0600"},
    }


def validate_published_fixture(
    checkout: pathlib.Path,
    rendered_compose_path: pathlib.Path,
    expected_blob_source: pathlib.Path,
    key_volume_metadata_path: pathlib.Path,
) -> tuple[str, str]:
    fixture_module = load_fixture_module(checkout)
    blob_mode = fixture_module.blob_mode
    blob_source = rendered_blob_bind(rendered_compose_path, expected_blob_source)
    key_source, key_name = rendered_key_volume(rendered_compose_path)
    rendered_authority_bind(
        rendered_compose_path, checkout / ".state/blob-mode"
    )
    key_metadata = key_volume_metadata(key_volume_metadata_path)
    storage_id = "lima-bind:" + hashlib.sha256(blob_source.encode("utf-8")).hexdigest()

    state_dir = checkout / ".state/blob-mode"
    record_path = state_dir / "mode.json"
    journal_path = state_dir / "journal/0000000001.json"
    try:
        record_bytes = record_path.read_bytes()
        journal_bytes = journal_path.read_bytes()
        record = json.loads(record_bytes)
    except (OSError, json.JSONDecodeError) as error:
        raise SystemExit(f"could not read published Lima blob-mode authority: {error}") from error
    if record_bytes != journal_bytes:
        raise SystemExit("published Lima blob-mode record does not match its journal head")
    if (
        not isinstance(record, dict)
        or record.get("schema") != blob_mode.SCHEMA
        or type(record.get("generation")) is not int
        or record.get("generation") != 1
        or record.get("outcome") != "initial-local"
        or not isinstance(record.get("transition_id"), str)
        or record.get("backend") != {"kind": "local", "dir": blob_mode.BLOB_TARGET}
        or record.get("volumes") != {"tgblobs": storage_id, "rustfsdata": None}
        or not isinstance(record.get("evidence"), dict)
    ):
        raise SystemExit("published Lima blob-mode record does not describe the rendered blob bind")

    report_path = blob_mode.report_path(
        checkout / ".state/teagram-demo/reports", record["transition_id"]
    )
    try:
        report_bytes = report_path.read_bytes()
        report = json.loads(report_bytes)
    except (OSError, json.JSONDecodeError) as error:
        raise SystemExit(f"could not read published Lima blob-mode report: {error}") from error
    if hashlib.sha256(report_bytes).hexdigest() != record["evidence"].get("report_sha256"):
        raise SystemExit("published Lima blob-mode report digest does not match its authority")

    try:
        rendered_bytes = rendered_compose_path.read_bytes()
        json.loads(rendered_bytes)
    except (OSError, json.JSONDecodeError) as error:
        raise SystemExit(f"could not read rendered Lima Compose config: {error}") from error
    fixture = report.get("lima_ci_fixture") if isinstance(report, dict) else None
    baseline = report.get("baseline") if isinstance(report, dict) else None
    target = report.get("target") if isinstance(report, dict) else None
    baseline_info = baseline if isinstance(baseline, dict) else {}
    target_info = target if isinstance(target, dict) else {}
    baseline_containers = baseline.get("containers") if isinstance(baseline, dict) else None
    baseline_items = baseline_containers.get("containers") if isinstance(baseline_containers, dict) else None
    baseline_teagramd = [
        item for item in baseline_items
        if isinstance(item, dict) and item.get("service") == "teagramd"
    ] if isinstance(baseline_items, list) else []
    compose = target.get("compose") if isinstance(target, dict) else None
    services = compose.get("services") if isinstance(compose, dict) else None
    volumes = compose.get("volumes") if isinstance(compose, dict) else None
    target_teagramd = [
        item for item in services
        if isinstance(item, dict) and item.get("name") == "teagramd"
    ] if isinstance(services, list) else []
    expected_blob = {
        "type": "bind",
        "source": blob_source,
        "target": blob_mode.BLOB_TARGET,
        "read_only": False,
        "storage_id": storage_id,
    }
    expected_baseline_blob = {
        "type": "bind",
        "source": blob_source,
        "target": blob_mode.BLOB_TARGET,
        "rw": True,
        "storage_id": storage_id,
    }
    expected_key_mount = {
        "type": "volume",
        "source": key_name,
        "target": blob_mode.KEY_TARGET,
        "read_only": False,
    }
    expected_fixture = {
        "blob_mount": expected_blob,
        "key_volume": {
            "compose_source": key_source,
            "name": key_name,
            "target": blob_mode.KEY_TARGET,
            "read_only": False,
            "metadata": key_metadata,
        },
    }
    if (
        not isinstance(report, dict)
        or report.get("schema") != blob_mode.REPORT_SCHEMA
        or report.get("inspection_kind") != "ci-lima-bind-fixture"
        or baseline_info.get("source") != "ci-lima-rendered-compose"
        or target_info.get("source") != "rendered-lima-compose"
        or fixture != expected_fixture
        or target_info.get("artifact_sha256") != hashlib.sha256(rendered_bytes).hexdigest()
        or len(baseline_teagramd) != 1
        or baseline_teagramd[0].get("backend") != record["backend"]
        or baseline_teagramd[0].get("tgblobs_mounts") != [expected_baseline_blob]
        or baseline_teagramd[0].get("tgkey_mounts") != [expected_key_mount]
        or len(target_teagramd) != 1
        or target_teagramd[0].get("backend") != record["backend"]
        or target_teagramd[0].get("tgblobs_mounts") != [expected_blob]
        or target_teagramd[0].get("tgkey_mounts") != [expected_key_mount]
        or not isinstance(volumes, dict)
        or volumes.get("tgblobs") != storage_id
        or volumes.get("tgkey") != key_name
        or volumes.get("rustfsdata") is not None
    ):
        raise SystemExit("published Lima blob-mode report disagrees with rendered bind or key-volume metadata")
    return blob_source, key_name


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--checkout", type=pathlib.Path, required=True)
    parser.add_argument("--rendered-compose", type=pathlib.Path, required=True)
    parser.add_argument("--expected-blob-source", type=pathlib.Path, required=True)
    parser.add_argument("--key-volume-metadata", type=pathlib.Path, required=True)
    parser.add_argument("--validate-only", action="store_true")
    args = parser.parse_args()

    checkout = args.checkout.resolve(strict=True)
    fixture_root = checkout.parent
    if args.validate_only:
        blob_source, key_name = validate_published_fixture(
            checkout,
            args.rendered_compose,
            args.expected_blob_source,
            args.key_volume_metadata,
        )
        print(
            "blob_mode=valid outcome=initial-local backend=local "
            f"lima_blob_bind={blob_source} lima_key_volume={key_name}"
        )
        return

    blob_source = rendered_blob_bind(args.rendered_compose, args.expected_blob_source)
    key_source, key_name = rendered_key_volume(args.rendered_compose)
    rendered_authority_bind(args.rendered_compose, checkout / ".state/blob-mode")
    key_metadata = key_volume_metadata(args.key_volume_metadata)
    storage_id = "lima-bind:" + hashlib.sha256(blob_source.encode("utf-8")).hexdigest()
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
    # The record uses a logical bind identity. The report below carries the
    # actual Lima bind and resolved key-volume metadata, rather than claiming
    # either is a synthetic Docker named volume.
    fixture.volume = storage_id
    state_dir, report_root, _lock_path = fixture.create_initial_authority(
        fixture_root,
        checkout_dir=checkout,
    )

    production_report_root = checkout / ".state/teagram-demo/reports"
    production_report_root.parent.mkdir(mode=0o755, parents=True, exist_ok=True)
    os.replace(report_root, production_report_root)

    blob_mode = fixture_module.blob_mode
    record_path = state_dir / "mode.json"
    record = json.loads(record_path.read_text(encoding="utf-8"))
    report_path = blob_mode.report_path(production_report_root, record["transition_id"])
    report = json.loads(report_path.read_text(encoding="utf-8"))
    baseline_containers = report["baseline"]["containers"]
    baseline_teagramd = next(
        item for item in baseline_containers["containers"] if item.get("service") == "teagramd"
    )
    rendered_compose = report["target"]["compose"]
    target_teagramd = next(
        item for item in rendered_compose["services"] if item.get("name") == "teagramd"
    )
    blob_target_mount = {
        "type": "bind",
        "source": blob_source,
        "target": blob_mode.BLOB_TARGET,
        "read_only": False,
        "storage_id": storage_id,
    }
    blob_baseline_mount = {
        "type": "bind",
        "source": blob_source,
        "target": blob_mode.BLOB_TARGET,
        "rw": True,
        "storage_id": storage_id,
    }
    key_mount = {
        "type": "volume",
        "source": key_name,
        "target": blob_mode.KEY_TARGET,
        "read_only": False,
    }
    baseline_teagramd["tgblobs_mounts"] = [blob_baseline_mount]
    baseline_teagramd["tgkey_mounts"] = [key_mount]
    target_teagramd["tgblobs_mounts"] = [blob_target_mount]
    target_teagramd["tgkey_mounts"] = [key_mount]
    rendered_compose["volumes"]["tgblobs"] = storage_id
    rendered_compose["volumes"]["tgkey"] = key_name
    report["inspection_kind"] = "ci-lima-bind-fixture"
    report["baseline"]["source"] = "ci-lima-rendered-compose"
    report["target"]["source"] = "rendered-lima-compose"
    report["target"]["artifact_sha256"] = hashlib.sha256(
        args.rendered_compose.read_bytes()
    ).hexdigest()
    report["lima_ci_fixture"] = {
        "blob_mount": blob_target_mount,
        "key_volume": {
            "compose_source": key_source,
            "name": key_name,
            "target": blob_mode.KEY_TARGET,
            "read_only": False,
            "metadata": key_metadata,
        },
    }
    report_bytes = (json.dumps(report, sort_keys=True, separators=(",", ":")) + "\n").encode("utf-8")
    report_path.write_bytes(report_bytes)
    record["evidence"]["report_sha256"] = hashlib.sha256(report_bytes).hexdigest()
    record_bytes = (json.dumps(record, sort_keys=True, separators=(",", ":")) + "\n").encode("utf-8")
    (state_dir / "journal/0000000001.json").write_bytes(record_bytes)
    record_path.write_bytes(record_bytes)

    blob_source, key_name = validate_published_fixture(
        checkout,
        args.rendered_compose,
        args.expected_blob_source,
        args.key_volume_metadata,
    )

    shutil.rmtree(fixture_root / "reports", ignore_errors=True)
    print(
        "blob_mode=valid outcome=initial-local backend=local "
        f"lima_blob_bind={blob_source} lima_key_volume={key_name}"
    )


if __name__ == "__main__":
    main()
