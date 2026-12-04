import hashlib
import io
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import tempfile
import unittest
import zipfile
from unittest import mock

import go_build_cache_baseline
import prune_go_build_cache
import restore_go_build_cache_mtimes


WORKFLOW = Path(__file__).parents[1] / "workflows" / "ci.yml"


class ActionsCachePolicyTests(unittest.TestCase):
    def test_deploy_workflow_diagnostic_only_restores_go_caches(self) -> None:
        workflow = WORKFLOW.read_text(encoding="utf-8")
        match = re.search(
            r"(?ms)^  check-deploy-workflow:\n(?P<body>.*?)(?=^  [A-Za-z0-9_-]+:\n|\Z)",
            workflow,
        )
        self.assertIsNotNone(match, "missing deploy workflow diagnostic job")
        body = match.group("body")
        self.assertEqual(body.count("uses: actions/cache/restore@v6.1.0"), 2)
        self.assertIn("path: ~/go/pkg/mod", body)
        self.assertIn("path: ~/.cache/go-build", body)
        self.assertIn("run: go mod download", body)
        self.assertNotIn("uses: actions/cache@", body)

    def test_buildkit_cache_writes_are_main_only(self) -> None:
        workflow = WORKFLOW.read_text(encoding="utf-8")
        cache_to_values = re.findall(r"(?m)^\s*cache-to:\s*(.+)$", workflow)

        self.assertEqual(len(cache_to_values), 4)
        for value in cache_to_values:
            with self.subTest(value=value):
                self.assertIn("github.ref == 'refs/heads/main'", value)
                self.assertIn("|| ''", value)

    def test_go_build_cache_tar_round_trip_preserves_executable_mode(self) -> None:
        with tempfile.TemporaryDirectory(prefix="go-build-cache-mode-") as temporary:
            root = Path(temporary)
            cache = root / "cache" / "go-build"
            cache.mkdir(parents=True)
            scripts = Path(__file__).parent
            baseline = root / "go-build-cache-before.list"
            subprocess.run(
                ["bash", str(scripts / "snapshot_go_build_cache.sh"), str(cache), str(baseline)],
                check=True,
            )
            executable = cache / "entry" / "teagramd"
            executable.parent.mkdir()
            executable.write_bytes(b"compiled server")
            executable.chmod(0o755)

            archive = root / "go-build-cache.tar"
            mtime_manifest = root / "go-build-cache-mtimes.tsv"
            trim_state = root / "go-build-cache-trim-state.txt"
            subprocess.run(
                [
                    "bash",
                    str(scripts / "archive_go_build_cache_delta.sh"),
                    str(cache),
                    str(baseline),
                    str(archive),
                    str(mtime_manifest),
                    str(trim_state),
                ],
                check=True,
            )
            artifact = root / "artifact.zip"
            with zipfile.ZipFile(artifact, "w") as zipped:
                file_info = zipfile.ZipInfo(archive.name)
                file_info.external_attr = (stat.S_IFREG | 0o644) << 16
                zipped.writestr(file_info, archive.read_bytes())

            downloaded = root / "downloaded"
            downloaded.mkdir()
            with zipfile.ZipFile(artifact) as zipped:
                zipped.extractall(downloaded)
            restored = root / "restored"
            restored.mkdir()
            subprocess.run(
                ["tar", "-xf", str(downloaded / archive.name), "-C", str(restored)],
                check=True,
            )

            restored_executable = restored / "go-build" / "entry" / "teagramd"
            self.assertEqual(stat.S_IMODE(restored_executable.stat().st_mode), 0o755)

    def test_go_build_cache_snapshots_archive_only_new_files(self) -> None:
        scripts = Path(__file__).parent
        snapshot_script = scripts / "snapshot_go_build_cache.sh"
        archive_script = scripts / "archive_go_build_cache_delta.sh"

        with tempfile.TemporaryDirectory(prefix="go-build-cache-delta-") as temporary:
            root = Path(temporary)
            cache = root / "cache" / "go-build"
            existing = cache / "00" / "existing-d"
            existing.parent.mkdir(parents=True)
            existing.write_bytes(b"from prior cache")
            baseline = root / "go-build-cache-before.list"
            archive = root / "go-build-cache-delta.tar"
            mtime_manifest = root / "go-build-cache-mtimes.tsv"
            trim_state = root / "go-build-cache-trim-state.txt"

            subprocess.run(
                ["bash", str(snapshot_script), str(cache), str(baseline)],
                check=True,
            )

            added = cache / "01" / "new-d"
            added.parent.mkdir()
            added.write_bytes(b"from this job")
            subprocess.run(
                [
                    "bash",
                    str(archive_script),
                    str(cache),
                    str(baseline),
                    str(archive),
                    str(mtime_manifest),
                    str(trim_state),
                ],
                check=True,
            )

            listing = subprocess.run(
                ["tar", "-tf", str(archive)],
                check=True,
                capture_output=True,
                text=True,
            ).stdout.splitlines()
            self.assertIn("go-build/01/new-d", listing)
            self.assertNotIn("go-build/00/existing-d", listing)
            self.assertEqual(mtime_manifest.read_text(encoding="ascii"), "unchanged\n")
            self.assertEqual(trim_state.read_text(encoding="ascii"), "unchanged\n")

            restored = root / "restored"
            restored_cache = restored / "go-build"
            restored_cache.mkdir(parents=True)
            restored_existing = restored_cache / "00" / "existing-d"
            restored_existing.parent.mkdir()
            restored_existing.write_bytes(existing.read_bytes())
            subprocess.run(
                ["tar", "-xf", str(archive), "-C", str(restored)],
                check=True,
            )
            self.assertEqual(
                (restored_cache / "01" / "new-d").read_bytes(), b"from this job"
            )

            second = root / "go-build-cache-overlap.tar"
            overlap = root / "overlap" / "go-build"
            conflicting = overlap / "01" / "new-d"
            conflicting.parent.mkdir(parents=True)
            conflicting.write_bytes(b"from this job")
            other = overlap / "02" / "other-d"
            other.parent.mkdir()
            other.write_bytes(b"another job's cache entry")
            subprocess.run(
                ["tar", "-cf", str(second), "-C", str(overlap.parent), "go-build"],
                check=True,
            )
            subprocess.run(
                ["tar", "-xf", str(second), "-C", str(restored)],
                check=True,
            )
            self.assertEqual(
                (restored_cache / "01" / "new-d").read_bytes(), b"from this job"
            )
            self.assertEqual(
                (restored_cache / "02" / "other-d").read_bytes(),
                b"another job's cache entry",
            )

    def test_go_build_cache_rewritten_action_index_reaches_the_next_run(self) -> None:
        scripts = Path(__file__).parent
        action_id = "a" * 64
        old_output_id = "b" * 64
        new_output_id = "c" * 64
        old_payload = b"previous action output"
        new_payload = b"rebuilt action output"
        baseline_mtime_ns = 1_700_000_000_123_456_789
        updated_mtime_ns = 1_700_000_123_456_789_000

        with tempfile.TemporaryDirectory(prefix="go-build-cache-index-update-") as temporary:
            root = Path(temporary)
            cache = root / "cache" / "go-build"
            shard = cache / "00"
            shard.mkdir(parents=True)
            action_index = shard / f"{action_id}-a"
            action_index.write_text(
                f"v1 {action_id} {old_output_id} {len(old_payload)} 1\n",
                encoding="ascii",
            )
            (shard / f"{old_output_id}-d").write_bytes(old_payload)
            os.utime(action_index, ns=(baseline_mtime_ns, baseline_mtime_ns))
            os.utime(shard / f"{old_output_id}-d", ns=(baseline_mtime_ns, baseline_mtime_ns))
            os.utime(shard, ns=(baseline_mtime_ns, baseline_mtime_ns))

            baseline = root / "first-run-baseline.list"
            subprocess.run(
                ["bash", str(scripts / "snapshot_go_build_cache.sh"), str(cache), str(baseline)],
                check=True,
            )

            action_index.write_text(
                f"v1 {action_id} {new_output_id} {len(new_payload)} 2\n",
                encoding="ascii",
            )
            (shard / f"{new_output_id}-d").write_bytes(new_payload)
            os.utime(action_index, ns=(updated_mtime_ns, updated_mtime_ns))
            os.utime(shard, ns=(updated_mtime_ns, updated_mtime_ns))

            archive = root / "first-run-delta.tar"
            mtime_manifest = root / "first-run-mtimes.tsv"
            trim_state = root / "first-run-trim-state.txt"
            subprocess.run(
                [
                    "bash",
                    str(scripts / "archive_go_build_cache_delta.sh"),
                    str(cache),
                    str(baseline),
                    str(archive),
                    str(mtime_manifest),
                    str(trim_state),
                ],
                check=True,
            )
            archive_files = set(
                subprocess.run(
                    ["tar", "-tf", str(archive)],
                    check=True,
                    capture_output=True,
                    text=True,
                ).stdout.splitlines()
            )
            self.assertIn(f"go-build/00/{action_id}-a", archive_files)
            self.assertIn(f"go-build/00/{new_output_id}-d", archive_files)
            self.assertNotIn(f"go-build/00/{old_output_id}-d", archive_files)
            self.assertIn(
                f"00/{action_id}-a\t1700000123.4567890000\n",
                mtime_manifest.read_text(encoding="ascii"),
            )

            second_run_cache = root / "second-run" / "go-build"
            second_run_shard = second_run_cache / "00"
            second_run_shard.mkdir(parents=True)
            (second_run_shard / f"{action_id}-a").write_text(
                f"v1 {action_id} {old_output_id} {len(old_payload)} 1\n",
                encoding="ascii",
            )
            (second_run_shard / f"{old_output_id}-d").write_bytes(old_payload)
            os.utime(second_run_shard / f"{action_id}-a", ns=(baseline_mtime_ns, baseline_mtime_ns))
            os.utime(second_run_shard / f"{old_output_id}-d", ns=(baseline_mtime_ns, baseline_mtime_ns))
            subprocess.run(
                ["tar", "-xf", str(archive), "-C", str(second_run_cache.parent)],
                check=True,
            )
            subprocess.run(
                [
                    "python3",
                    str(scripts / "restore_go_build_cache_mtimes.py"),
                    str(second_run_cache),
                    "--mtime-manifests",
                    str(mtime_manifest),
                    "--trim-state-manifests",
                    str(trim_state),
                ],
                check=True,
            )
            restored_action_index = second_run_shard / f"{action_id}-a"
            self.assertEqual(restored_action_index.stat().st_mtime_ns, updated_mtime_ns)

            second_run_baseline = root / "second-run-baseline.list"
            subprocess.run(
                [
                    "bash",
                    str(scripts / "snapshot_go_build_cache.sh"),
                    str(second_run_cache),
                    str(second_run_baseline),
                ],
                check=True,
            )
            self.assertIn(
                f"00/{action_id}-a\t1700000123.4567890000\tf\t"
                f"{hashlib.sha256(restored_action_index.read_bytes()).hexdigest()}\n",
                second_run_baseline.read_text(encoding="utf-8"),
            )
            restored_index = restored_action_index.read_text(encoding="ascii").split()
            restored_output_id = restored_index[2]
            self.assertEqual(restored_output_id, new_output_id)
            self.assertEqual(
                (second_run_shard / f"{restored_output_id}-d").read_bytes(),
                new_payload,
            )

    def test_go_build_cache_later_hit_cannot_replace_rewritten_action_index(self) -> None:
        scripts = Path(__file__).parent
        action_id = "d" * 64
        old_output_id = "e" * 64
        new_output_id = "f" * 64
        old_payload = b"previous action output"
        new_payload = b"rebuilt action output"
        baseline_mtime_ns = 1_700_000_000_123_456_789
        rewritten_mtime_ns = 1_700_000_123_456_789_000
        hit_mtime_ns = 1_700_000_124_456_789_000

        with tempfile.TemporaryDirectory(prefix="go-build-cache-index-workers-") as temporary:
            root = Path(temporary)
            baseline_cache = root / "baseline" / "go-build"
            baseline_shard = baseline_cache / "00"
            baseline_shard.mkdir(parents=True)
            baseline_index = baseline_shard / f"{action_id}-a"
            old_payload_path = baseline_shard / f"{old_output_id}-d"
            old_index_content = f"v1 {action_id} {old_output_id} {len(old_payload)} 1\n"
            baseline_index.write_text(old_index_content, encoding="ascii")
            old_payload_path.write_bytes(old_payload)
            os.utime(baseline_index, ns=(baseline_mtime_ns, baseline_mtime_ns))
            os.utime(old_payload_path, ns=(baseline_mtime_ns, baseline_mtime_ns))
            os.utime(baseline_shard, ns=(baseline_mtime_ns, baseline_mtime_ns))

            workers = root / "go-build-cache"
            worker_caches = {
                "build-linux-amd64": workers / "build-linux-amd64" / "go-build",
                "test-go-fleet-cap": workers / "test-go-fleet-cap" / "go-build",
            }
            baselines: dict[str, Path] = {}
            archives: dict[str, Path] = {}
            mtime_manifests: list[Path] = []
            trim_state_manifests: list[Path] = []
            for worker, cache in worker_caches.items():
                cache.parent.mkdir(parents=True)
                shutil.copytree(baseline_cache, cache)
                baseline_manifest = root / f"{worker}-baseline.tsv"
                baselines[worker] = baseline_manifest
                subprocess.run(
                    [
                        "bash",
                        str(scripts / "snapshot_go_build_cache.sh"),
                        str(cache),
                        str(baseline_manifest),
                    ],
                    check=True,
                )

            baseline_rows = [
                line.split("\t")
                for line in baselines["build-linux-amd64"].read_text(
                    encoding="utf-8"
                ).splitlines()
            ]
            index_row = next(row for row in baseline_rows if row[0].endswith("-a"))
            payload_row = next(row for row in baseline_rows if row[0].endswith("-d"))
            self.assertEqual(
                index_row[3], hashlib.sha256(old_index_content.encode("ascii")).hexdigest()
            )
            self.assertEqual(payload_row[3], "")

            rewriter_cache = worker_caches["build-linux-amd64"]
            rewriter_shard = rewriter_cache / "00"
            (rewriter_shard / f"{action_id}-a").write_text(
                f"v1 {action_id} {new_output_id} {len(new_payload)} 2\n",
                encoding="ascii",
            )
            (rewriter_shard / f"{new_output_id}-d").write_bytes(new_payload)
            os.utime(
                rewriter_shard / f"{action_id}-a",
                ns=(rewritten_mtime_ns, rewritten_mtime_ns),
            )

            hitter_cache = worker_caches["test-go-fleet-cap"]
            hitter_shard = hitter_cache / "00"
            os.utime(
                hitter_shard / f"{action_id}-a",
                ns=(hit_mtime_ns, hit_mtime_ns),
            )
            os.utime(
                hitter_shard / f"{old_output_id}-d",
                ns=(hit_mtime_ns, hit_mtime_ns),
            )

            for worker, cache in worker_caches.items():
                archive_dir = workers / worker
                archive = archive_dir / "go-build-cache.tar"
                mtime_manifest = archive_dir / "go-build-cache-mtimes.tsv"
                trim_state = archive_dir / "go-build-cache-trim-state.txt"
                archives[worker] = archive
                mtime_manifests.append(mtime_manifest)
                trim_state_manifests.append(trim_state)
                subprocess.run(
                    [
                        "bash",
                        str(scripts / "archive_go_build_cache_delta.sh"),
                        str(cache),
                        str(baselines[worker]),
                        str(archive),
                        str(mtime_manifest),
                        str(trim_state),
                    ],
                    check=True,
                )

            hitter_listing = subprocess.run(
                ["tar", "-tf", str(archives["test-go-fleet-cap"])],
                check=True,
                capture_output=True,
                text=True,
            ).stdout.splitlines()
            self.assertNotIn(f"go-build/00/{action_id}-a", hitter_listing)

            merged = root / "merged"
            merged_cache = merged / "go-build"
            shutil.copytree(baseline_cache, merged_cache)
            for worker in sorted(archives):
                subprocess.run(
                    ["tar", "-xf", str(archives[worker]), "-C", str(merged)],
                    check=True,
                )
            subprocess.run(
                [
                    "python3",
                    str(scripts / "restore_go_build_cache_mtimes.py"),
                    str(merged_cache),
                    "--mtime-manifests",
                    *(str(path) for path in mtime_manifests),
                    "--trim-state-manifests",
                    *(str(path) for path in trim_state_manifests),
                ],
                check=True,
            )

            merged_index = (merged_cache / "00" / f"{action_id}-a").read_text(
                encoding="ascii"
            ).split()
            self.assertEqual(merged_index[2], new_output_id)
            self.assertEqual(
                (merged_cache / "00" / f"{new_output_id}-d").read_bytes(),
                new_payload,
            )

    def test_go_build_cache_worker_hit_and_merge_miss_skips_snapshot_save(self) -> None:
        matched_key = "go-build-v2-Linux-sum-hash-12345-1"
        mode, expected_key = go_build_cache_baseline.select_worker_baseline(
            [matched_key] * 8
        )

        self.assertEqual((mode, expected_key), ("matched", matched_key))
        self.assertFalse(
            go_build_cache_baseline.baseline_is_available(
                mode, expected_key, "", ""
            )
        )

        self.assertEqual(
            go_build_cache_baseline.select_worker_baseline([""] * 8),
            ("empty", ""),
        )
        self.assertTrue(
            go_build_cache_baseline.baseline_is_available("empty", "", "", "")
        )

        self.assertEqual(
            go_build_cache_baseline.select_worker_baseline(
                [matched_key, "", *([matched_key] * 6)]
            ),
            ("skip", ""),
        )

    def test_go_build_cache_exports_and_restores_touched_baseline_mtimes(self) -> None:
        scripts = Path(__file__).parent
        with tempfile.TemporaryDirectory(prefix="go-build-cache-touched-") as temporary:
            root = Path(temporary)
            cache = root / "cache" / "go-build"
            existing = cache / "00" / "existing-d"
            existing.parent.mkdir(parents=True)
            existing.write_bytes(b"from prior cache")
            executable_dir = cache / "00" / "executable-d"
            executable_dir.mkdir()
            (executable_dir / "teagramd").write_bytes(b"cached executable")
            trim_file = cache / "trim.txt"
            trim_file.write_text("1700000000", encoding="ascii")
            baseline_mtime_ns = 1_700_000_000_123_456_789
            touched_mtime_ns = 1_700_000_123_456_789_000
            os.utime(existing, ns=(baseline_mtime_ns, baseline_mtime_ns))
            os.utime(executable_dir, ns=(baseline_mtime_ns, baseline_mtime_ns))
            os.utime(trim_file, ns=(baseline_mtime_ns, baseline_mtime_ns))

            baseline = root / "go-build-cache-before.list"
            subprocess.run(
                ["bash", str(scripts / "snapshot_go_build_cache.sh"), str(cache), str(baseline)],
                check=True,
            )
            os.utime(existing, ns=(touched_mtime_ns, touched_mtime_ns))
            os.utime(executable_dir, ns=(touched_mtime_ns, touched_mtime_ns))
            trim_file.write_text("1700000123", encoding="ascii")
            os.utime(trim_file, ns=(touched_mtime_ns, touched_mtime_ns))

            archive = root / "go-build-cache-delta.tar"
            mtime_manifest = root / "go-build-cache-mtimes.tsv"
            trim_state = root / "go-build-cache-trim-state.txt"
            subprocess.run(
                [
                    "bash",
                    str(scripts / "archive_go_build_cache_delta.sh"),
                    str(cache),
                    str(baseline),
                    str(archive),
                    str(mtime_manifest),
                    str(trim_state),
                ],
                check=True,
            )
            self.assertEqual(
                mtime_manifest.read_text(encoding="utf-8"),
                "00/executable-d\t1700000123.4567890000\n"
                "00/existing-d\t1700000123.4567890000\n"
                "trim.txt\t1700000123.4567890000\n",
            )
            self.assertEqual(trim_state.read_text(encoding="ascii"), "1700000123")
            self.assertEqual(
                subprocess.run(
                    ["tar", "-tf", str(archive)],
                    check=True,
                    capture_output=True,
                    text=True,
                ).stdout.splitlines(),
                ["go-build/"],
            )

            restored = root / "restored" / "go-build"
            restored_existing = restored / "00" / "existing-d"
            restored_existing.parent.mkdir(parents=True)
            restored_existing.write_bytes(existing.read_bytes())
            os.utime(restored_existing, ns=(baseline_mtime_ns, baseline_mtime_ns))
            restored_executable_dir = restored / "00" / "executable-d"
            restored_executable_dir.mkdir()
            (restored_executable_dir / "teagramd").write_bytes(b"cached executable")
            restored_trim_file = restored / "trim.txt"
            restored_trim_file.write_text("1700000000", encoding="ascii")
            os.utime(
                restored_executable_dir,
                ns=(baseline_mtime_ns, baseline_mtime_ns),
            )
            os.utime(restored_trim_file, ns=(baseline_mtime_ns, baseline_mtime_ns))
            subprocess.run(
                ["tar", "-xf", str(archive), "-C", str(restored.parent)],
                check=True,
            )

            older_manifest = root / "older-mtimes.tsv"
            older_manifest.write_text(
                "00/existing-d\t1700000060.000000000\n", encoding="utf-8"
            )
            older_trim_state = root / "older-trim-state.txt"
            older_trim_state.write_text("1700000060", encoding="ascii")
            subprocess.run(
                [
                    "python3",
                    str(scripts / "restore_go_build_cache_mtimes.py"),
                    str(restored),
                    "--mtime-manifests",
                    str(mtime_manifest),
                    str(older_manifest),
                    "--trim-state-manifests",
                    str(trim_state),
                    str(older_trim_state),
                ],
                check=True,
            )
            self.assertEqual(restored_existing.stat().st_mtime_ns, touched_mtime_ns)
            self.assertEqual(
                restored_executable_dir.stat().st_mtime_ns, touched_mtime_ns
            )
            self.assertEqual(restored_trim_file.read_text(encoding="ascii"), "1700000123")
            self.assertEqual(restored_trim_file.stat().st_mtime_ns, touched_mtime_ns)

    def test_go_build_cache_mtime_restore_rejects_unsafe_paths(self) -> None:
        scripts = Path(__file__).parent
        restore_script = scripts / "restore_go_build_cache_mtimes.py"
        baseline_mtime_ns = 1_700_000_000_123_456_789
        restored_mtime = "1800000000.0000000000"

        def prepare(root: Path) -> tuple[Path, Path, Path, Path]:
            cache = root / "cache" / "go-build"
            sentinel = cache / "00" / "sentinel"
            sentinel.parent.mkdir(parents=True)
            sentinel.write_bytes(b"unchanged cache entry")
            os.utime(sentinel, ns=(baseline_mtime_ns, baseline_mtime_ns))
            mtime_manifest = root / "mtimes.tsv"
            trim_state_manifest = root / "trim-state.txt"
            trim_state_manifest.write_text("unchanged\n", encoding="ascii")
            return cache, sentinel, mtime_manifest, trim_state_manifest

        def run_restore(
            cache: Path, mtime_manifest: Path, trim_state_manifest: Path
        ) -> subprocess.CompletedProcess[str]:
            return subprocess.run(
                [
                    "python3",
                    str(restore_script),
                    str(cache),
                    "--mtime-manifests",
                    str(mtime_manifest),
                    "--trim-state-manifests",
                    str(trim_state_manifest),
                ],
                capture_output=True,
                text=True,
            )

        def assert_rejected_without_changes(
            result: subprocess.CompletedProcess[str],
            sentinel: Path,
            outside_targets: tuple[Path, ...] = (),
            expected_error: str = "",
        ) -> None:
            self.assertEqual(result.returncode, 1, result.stderr)
            if expected_error:
                self.assertIn(expected_error, result.stderr)
            self.assertEqual(sentinel.stat().st_mtime_ns, baseline_mtime_ns)
            for target in outside_targets:
                self.assertEqual(target.stat().st_mtime_ns, baseline_mtime_ns)

        with tempfile.TemporaryDirectory(prefix="go-build-cache-invalid-path-") as temporary:
            root = Path(temporary)
            cache, sentinel, mtime_manifest, trim_state_manifest = prepare(root)
            invalid_paths = (
                ("parent traversal", "../outside"),
                ("empty path", ""),
                ("empty path component", "00//sentinel"),
                ("dot path component", "00/./sentinel"),
            )
            for name, relative_path in invalid_paths:
                with self.subTest(path_guard=name):
                    mtime_manifest.write_text(
                        f"{relative_path}\t{restored_mtime}\n", encoding="ascii"
                    )
                    assert_rejected_without_changes(
                        run_restore(cache, mtime_manifest, trim_state_manifest),
                        sentinel,
                        expected_error="invalid cache path",
                    )

        with tempfile.TemporaryDirectory(prefix="go-build-cache-symlink-") as temporary:
            root = Path(temporary)
            cache, sentinel, mtime_manifest, trim_state_manifest = prepare(root)
            outside_file = root / "outside-entry"
            outside_file.write_bytes(b"outside cache")
            os.utime(outside_file, ns=(baseline_mtime_ns, baseline_mtime_ns))
            cache_symlink = cache / "00" / "link"
            cache_symlink.symlink_to(outside_file)
            os.utime(
                cache_symlink,
                ns=(baseline_mtime_ns, baseline_mtime_ns),
                follow_symlinks=False,
            )
            mtime_manifest.write_text(
                f"00/link\t{restored_mtime}\n", encoding="ascii"
            )

            assert_rejected_without_changes(
                run_restore(cache, mtime_manifest, trim_state_manifest),
                sentinel,
                (outside_file,),
                expected_error="cache path is a symbolic link",
            )
            self.assertEqual(
                os.stat(cache_symlink, follow_symlinks=False).st_mtime_ns,
                baseline_mtime_ns,
            )

        with tempfile.TemporaryDirectory(prefix="go-build-cache-escape-") as temporary:
            root = Path(temporary)
            cache, sentinel, mtime_manifest, trim_state_manifest = prepare(root)
            outside_dir = root / "outside"
            outside_dir.mkdir()
            outside_file = outside_dir / "entry"
            outside_file.write_bytes(b"outside cache")
            os.utime(outside_file, ns=(baseline_mtime_ns, baseline_mtime_ns))
            (cache / "00" / "linked-dir").symlink_to(
                outside_dir, target_is_directory=True
            )
            mtime_manifest.write_text(
                f"00/linked-dir/entry\t{restored_mtime}\n", encoding="ascii"
            )

            assert_rejected_without_changes(
                run_restore(cache, mtime_manifest, trim_state_manifest),
                sentinel,
                (outside_file,),
                expected_error="cache path escapes Go build cache",
            )

        with tempfile.TemporaryDirectory(prefix="go-build-cache-trim-symlink-") as temporary:
            root = Path(temporary)
            cache, sentinel, mtime_manifest, trim_state_manifest = prepare(root)
            outside_file = root / "outside-trim"
            outside_file.write_text("1700000000", encoding="ascii")
            os.utime(outside_file, ns=(baseline_mtime_ns, baseline_mtime_ns))
            trim_symlink = cache / "trim.txt"
            trim_symlink.symlink_to(outside_file)
            os.utime(
                trim_symlink,
                ns=(baseline_mtime_ns, baseline_mtime_ns),
                follow_symlinks=False,
            )
            mtime_manifest.write_text(
                f"00/sentinel\t{restored_mtime}\n", encoding="ascii"
            )
            trim_state_manifest.write_text("1800000000\n", encoding="ascii")

            assert_rejected_without_changes(
                run_restore(cache, mtime_manifest, trim_state_manifest),
                sentinel,
                (outside_file,),
                expected_error="trim state path is a symbolic link",
            )
            self.assertEqual(
                os.stat(trim_symlink, follow_symlinks=False).st_mtime_ns,
                baseline_mtime_ns,
            )

        with tempfile.TemporaryDirectory(prefix="go-build-cache-trim-type-") as temporary:
            root = Path(temporary)
            cache, sentinel, mtime_manifest, trim_state_manifest = prepare(root)
            trim_dir = cache / "trim.txt"
            trim_dir.mkdir()
            os.utime(trim_dir, ns=(baseline_mtime_ns, baseline_mtime_ns))
            mtime_manifest.write_text(
                f"00/sentinel\t{restored_mtime}\n", encoding="ascii"
            )
            trim_state_manifest.write_text("1800000000\n", encoding="ascii")

            result = run_restore(cache, mtime_manifest, trim_state_manifest)
            self.assertEqual(result.returncode, 1, result.stderr)
            self.assertIn("trim state path is not a regular file", result.stderr)
            self.assertEqual(sentinel.stat().st_mtime_ns, baseline_mtime_ns)
            self.assertEqual(trim_dir.stat().st_mtime_ns, baseline_mtime_ns)

        with tempfile.TemporaryDirectory(prefix="go-build-cache-trim-escape-") as temporary:
            root = Path(temporary)
            cache, sentinel, mtime_manifest, trim_state_manifest = prepare(root)
            trim_file = cache / "trim.txt"
            trim_file.write_text("1700000000", encoding="ascii")
            os.utime(trim_file, ns=(baseline_mtime_ns, baseline_mtime_ns))
            outside_file = root / "outside-trim"
            outside_file.write_text("1700000000", encoding="ascii")
            os.utime(outside_file, ns=(baseline_mtime_ns, baseline_mtime_ns))
            mtime_manifest.write_text(
                f"00/sentinel\t{restored_mtime}\n", encoding="ascii"
            )
            trim_state_manifest.write_text("1800000000\n", encoding="ascii")

            cache_root = cache.resolve()
            resolved_trim_file = cache_root / "trim.txt"
            resolved_outside_file = outside_file.resolve()
            real_resolve = Path.resolve

            def resolve_trim_outside_cache(
                path: Path, *args: object, **kwargs: object
            ) -> Path:
                if path == resolved_trim_file:
                    return resolved_outside_file
                return real_resolve(path, *args, **kwargs)

            arguments = [
                str(restore_script),
                str(cache),
                "--mtime-manifests",
                str(mtime_manifest),
                "--trim-state-manifests",
                str(trim_state_manifest),
            ]
            stderr = io.StringIO()
            with (
                mock.patch.object(Path, "resolve", new=resolve_trim_outside_cache),
                mock.patch("sys.argv", arguments),
                mock.patch("sys.stderr", stderr),
            ):
                result = restore_go_build_cache_mtimes.main()

            self.assertEqual(result, 1)
            self.assertIn("trim state path escapes Go build cache", stderr.getvalue())
            self.assertEqual(sentinel.stat().st_mtime_ns, baseline_mtime_ns)
            self.assertEqual(trim_file.stat().st_mtime_ns, baseline_mtime_ns)
            self.assertEqual(outside_file.stat().st_mtime_ns, baseline_mtime_ns)

    def test_go_build_cache_empty_delta_archives_only_root_and_keeps_baseline(self) -> None:
        scripts = Path(__file__).parent
        with tempfile.TemporaryDirectory(prefix="go-build-cache-empty-delta-") as temporary:
            root = Path(temporary)
            cache = root / "cache" / "go-build"
            existing = cache / "00" / "existing-d"
            existing.parent.mkdir(parents=True)
            existing.write_bytes(b"restored baseline")
            baseline = root / "go-build-cache-before.list"
            archive = root / "go-build-cache-empty.tar"
            mtime_manifest = root / "go-build-cache-mtimes.tsv"
            trim_state = root / "go-build-cache-trim-state.txt"
            subprocess.run(
                ["bash", str(scripts / "snapshot_go_build_cache.sh"), str(cache), str(baseline)],
                check=True,
            )
            subprocess.run(
                [
                    "bash",
                    str(scripts / "archive_go_build_cache_delta.sh"),
                    str(cache),
                    str(baseline),
                    str(archive),
                    str(mtime_manifest),
                    str(trim_state),
                ],
                check=True,
            )

            listing = subprocess.run(
                ["tar", "-tf", str(archive)],
                check=True,
                capture_output=True,
                text=True,
            ).stdout.splitlines()
            self.assertEqual(listing, ["go-build/"])
            self.assertEqual(mtime_manifest.read_text(encoding="ascii"), "unchanged\n")
            self.assertEqual(trim_state.read_text(encoding="ascii"), "unchanged\n")

            restored = root / "restored"
            restored_existing = restored / "go-build" / "00" / "existing-d"
            restored_existing.parent.mkdir(parents=True)
            restored_existing.write_bytes(existing.read_bytes())
            subprocess.run(
                ["tar", "-xf", str(archive), "-C", str(restored)],
                check=True,
            )
            self.assertEqual(restored_existing.read_bytes(), b"restored baseline")

    def test_go_build_cache_is_readable_by_prs_and_all_suites_upload_outputs(self) -> None:
        workflow = WORKFLOW.read_text(encoding="utf-8")

        test_jobs = ("test-go", "test-go-e2e", "test-go-fleet-cap")
        artifact_output = (
            "build_cache_artifact_id: ${{ steps.upload_go_build_cache.outputs.artifact-id }}"
        )
        matched_key_output = (
            "build_cache_matched_key: ${{ steps.restore_go_build_cache.outputs.cache-matched-key }}"
        )
        artifact_name = (
            "go-build-cache-${{ github.run_id }}-${{ github.run_attempt }}-${{ github.job }}"
        )
        for job_name in test_jobs:
            match = re.search(
                rf"(?ms)^  {re.escape(job_name)}:\n(?P<body>.*?)(?=^  [A-Za-z0-9_-]+:\n|\Z)",
                workflow,
            )
            self.assertIsNotNone(match, f"missing {job_name} job")
            body = match.group("body")
            with self.subTest(job=job_name):
                self.assertIn(
                    "key: go-build-v2-${{ runner.os }}-"
                    "${{ hashFiles('**/go.sum') }}-${{ github.run_id }}-${{ github.run_attempt }}",
                    body,
                )
                self.assertIn(
                    "restore-keys: go-build-v2-${{ runner.os }}-"
                    "${{ hashFiles('**/go.sum') }}-",
                    body,
                )
                self.assertIn("uses: actions/cache/restore@v6.1.0", body)
                self.assertIn("id: restore_go_build_cache", body)
                baseline_step = re.search(
                    r"(?ms)^      - name: Record Go build cache baseline\n"
                    r"(?P<body>.*?)(?=^      - name:|\Z)",
                    body,
                )
                self.assertIsNotNone(baseline_step, "cache baseline step is missing")
                baseline_body = " ".join(baseline_step.group("body").split())
                self.assertIn("github.ref == 'refs/heads/main'", baseline_body)
                self.assertIn(
                    'snapshot_go_build_cache.sh "$HOME/.cache/go-build" '
                    '"$RUNNER_TEMP/go-build-cache-before.list"',
                    baseline_body,
                )
                self.assertLess(
                    body.index("- name: Restore Go build and test results"),
                    body.index("- name: Record Go build cache baseline"),
                )
                archive_step = re.search(
                    r"(?ms)^      - name: Archive Go build cache delta\n"
                    r"(?P<body>.*?)(?=^      - name:|\Z)",
                    body,
                )
                self.assertIsNotNone(archive_step, "build cache archive step is missing")
                archive_body = " ".join(archive_step.group("body").split())
                self.assertIn(
                    'archive_go_build_cache_delta.sh "$HOME/.cache/go-build" '
                    '"$RUNNER_TEMP/go-build-cache-before.list" '
                    '"$RUNNER_TEMP/go-build-cache.tar" '
                    '"$RUNNER_TEMP/go-build-cache-mtimes.tsv" '
                    '"$RUNNER_TEMP/go-build-cache-trim-state.txt"',
                    archive_body,
                )
                self.assertLess(
                    body.index("- name: Record Go build cache baseline"),
                    body.index("- name: Archive Go build cache delta"),
                )
                self.assertIn("name: Upload Go build cache delta", body)
                self.assertIn("id: upload_go_build_cache", body)
                self.assertIn(artifact_output, body)
                self.assertIn(matched_key_output, body)
                self.assertIn(f"name: {artifact_name}", body)
                self.assertIn(
                    "${{ runner.temp }}/go-build-cache.tar", body
                )
                self.assertIn(
                    "${{ runner.temp }}/go-build-cache-mtimes.tsv", body
                )
                self.assertIn(
                    "${{ runner.temp }}/go-build-cache-trim-state.txt", body
                )
                self.assertIn("retention-days: 1", body)
                self.assertNotIn("Prune previous Go build snapshots", body)
                self.assertNotIn("Save Go build and test results", body)

        cache_job = re.search(
            r"(?ms)^  ops-go-build-cache:\n(?P<body>.*?)(?=^  [A-Za-z0-9_-]+:\n|\Z)",
            workflow,
        )
        self.assertIsNotNone(cache_job, "missing Go build cache aggregation job")
        cache_body = cache_job.group("body")
        self.assertIn("name: 'ops: go-build-cache'", cache_body)
        self.assertIn("if: ${{ always() }}", cache_body)
        linux_targets = ("amd64", "arm64", "armv7", "mips", "mipsle")
        for target in linux_targets:
            self.assertIn(f"      - build-linux-{target}\n", cache_body)
        self.assertIn(
            "key: ${{ steps.baseline_plan.outputs.key }}",
            cache_body,
        )
        eligibility = cache_body.split("- name: Check whether the complete Go cache can be saved", 1)[1]
        for job_name, env_name in (
            ("test-go", "TEST_GO_RESULT"),
            ("test-go-e2e", "TEST_GO_E2E_RESULT"),
            ("test-go-fleet-cap", "TEST_GO_FLEET_CAP_RESULT"),
        ):
            self.assertIn(f"{env_name}: ${{{{ needs.{job_name}.result }}}}", eligibility)
            self.assertIn(f'"${env_name}" == "success"', eligibility)
        for target in linux_targets:
            job_name = f"build-linux-{target}"
            env_name = f"BUILD_LINUX_{target.upper()}_RESULT"
            self.assertIn(f"{env_name}: ${{{{ needs.{job_name}.result }}}}", eligibility)
            self.assertIn(f'"${env_name}" == "success"', eligibility)
        for job_name, env_name in (
            ("test-go", "TEST_GO_CACHE_ARTIFACT_ID"),
            ("test-go-e2e", "TEST_GO_E2E_CACHE_ARTIFACT_ID"),
            ("test-go-fleet-cap", "TEST_GO_FLEET_CAP_CACHE_ARTIFACT_ID"),
        ):
            self.assertIn(
                f"{env_name}: ${{{{ needs.{job_name}.outputs.build_cache_artifact_id }}}}",
                eligibility,
            )
        for target in linux_targets:
            job_name = f"build-linux-{target}"
            env_name = f"BUILD_LINUX_{target.upper()}_CACHE_ARTIFACT_ID"
            self.assertIn(
                f"{env_name}: ${{{{ needs.{job_name}.outputs.build_cache_artifact_id }}}}",
                eligibility,
            )
        cache_key_envs = (
            ("test-go", "TEST_GO_CACHE_MATCHED_KEY"),
            ("test-go-e2e", "TEST_GO_E2E_CACHE_MATCHED_KEY"),
            ("test-go-fleet-cap", "TEST_GO_FLEET_CAP_CACHE_MATCHED_KEY"),
            *(
                (
                    f"build-linux-{target}",
                    f"BUILD_LINUX_{target.upper()}_CACHE_MATCHED_KEY",
                )
                for target in linux_targets
            ),
        )
        for job_name, env_name in cache_key_envs:
            self.assertIn(
                f"{env_name}: ${{{{ needs.{job_name}.outputs.build_cache_matched_key }}}}",
                cache_body,
            )
        self.assertIn("python3 .github/scripts/go_build_cache_baseline.py select", cache_body)
        self.assertIn("id: baseline_plan", cache_body)
        self.assertIn(
            "BASELINE_MODE: ${{ steps.baseline_plan.outputs.mode }}",
            cache_body,
        )
        self.assertIn(
            "BASELINE_KEY: ${{ steps.baseline_plan.outputs.key }}",
            cache_body,
        )
        baseline_restore = re.search(
            r"(?ms)^      - name: Restore the previous Go build snapshot\n"
            r"(?P<body>.*?)(?=^      - name:|\Z)",
            cache_body,
        )
        self.assertIsNotNone(baseline_restore, "baseline cache restore step is missing")
        self.assertNotIn("restore-keys:", baseline_restore.group("body"))
        self.assertIn(
            "if: ${{ steps.eligibility.outputs.eligible == 'true' && "
            "steps.baseline_plan.outputs.mode == 'matched' }}",
            baseline_restore.group("body"),
        )
        self.assertIn("id: baseline_ready", cache_body)
        self.assertIn("python3 .github/scripts/go_build_cache_baseline.py verify", cache_body)
        self.assertIn("artifact_ids=(", eligibility)
        self.assertIn('for artifact_id in "${artifact_ids[@]}"; do', eligibility)
        self.assertIn('[[ ! "$artifact_id" =~ ^[0-9]+$ ]]', eligibility)
        self.assertIn("validated_artifact_ids=()", eligibility)
        self.assertIn('for existing_id in "${validated_artifact_ids[@]}"; do', eligibility)
        self.assertIn('validated_artifact_ids+=("$artifact_id")', eligibility)
        self.assertIn('"$GITHUB_REF" == "refs/heads/main"', eligibility)
        self.assertIn("steps.eligibility.outputs.eligible == 'true'", cache_body)
        self.assertIn("uses: actions/cache/restore@v6.1.0", cache_body)
        self.assertEqual(cache_body.count("uses: actions/download-artifact@v8.0.2"), 8)
        self.assertNotIn("pattern: go-build-cache-", cache_body)
        for job_name in test_jobs:
            self.assertIn(f"- name: Download Go build cache from {job_name}", cache_body)
            self.assertIn(
                f"artifact-ids: ${{{{ needs.{job_name}.outputs.build_cache_artifact_id }}}}",
                cache_body,
            )
            self.assertIn(
                f"path: ${{{{ runner.temp }}}}/go-build-cache/{job_name}",
                cache_body,
            )
            self.assertLess(
                cache_body.index(f"- name: Download Go build cache from {job_name}"),
                cache_body.index("- name: Prune previous Go build snapshots"),
            )
        baseline_ready_condition = (
            "if: ${{ steps.eligibility.outputs.eligible == 'true' && "
            "steps.baseline_ready.outputs.ready == 'true' }}"
        )
        for step_name in (
            *(f"Download Go build cache from {job_name}" for job_name in test_jobs),
            *(f"Download Go build cache from linux {target}" for target in linux_targets),
            "Restore Go build cache deltas and metadata",
            "Prune previous Go build snapshots",
            "Save Go build and test results",
        ):
            step = re.search(
                rf"(?ms)^      - name: {re.escape(step_name)}\n"
                rf"(?P<body>.*?)(?=^      - name:|\Z)",
                cache_body,
            )
            self.assertIsNotNone(step, f"missing conditional cache step: {step_name}")
            self.assertIn(baseline_ready_condition, step.group("body"))
        for target in linux_targets:
            step_name = f"Download Go build cache from linux {target}"
            self.assertIn(f"- name: {step_name}", cache_body)
            self.assertIn(
                f"artifact-ids: ${{{{ needs.build-linux-{target}.outputs.build_cache_artifact_id }}}}",
                cache_body,
            )
            self.assertIn(
                f"path: ${{{{ runner.temp }}}}/go-build-cache/build-linux-{target}",
                cache_body,
            )
            self.assertLess(
                cache_body.index(f"- name: {step_name}"),
                cache_body.index("- name: Prune previous Go build snapshots"),
            )
        self.assertLess(
            cache_body.index("- name: Download Go build cache from test-go-fleet-cap"),
            cache_body.index("- name: Prune previous Go build snapshots"),
        )
        restore_modes = cache_body.index("- name: Restore Go build cache deltas and metadata")
        self.assertLess(
            cache_body.index("- name: Download Go build cache from test-go-fleet-cap"),
            restore_modes,
        )
        self.assertIn('tar -xf "$snapshot" -C "$HOME/.cache"', cache_body[restore_modes:])
        self.assertNotIn("--skip-old-files", cache_body[restore_modes:])
        self.assertIn(
            "python3 .github/scripts/restore_go_build_cache_mtimes.py",
            cache_body[restore_modes:],
        )
        self.assertIn(
            '"$RUNNER_TEMP"/go-build-cache/*/go-build-cache-mtimes.tsv',
            cache_body[restore_modes:],
        )
        self.assertIn(
            '"$RUNNER_TEMP"/go-build-cache/*/go-build-cache-trim-state.txt',
            cache_body[restore_modes:],
        )
        self.assertIn("--trim-state-manifests", cache_body[restore_modes:])
        self.assertLess(
            restore_modes,
            cache_body.index("- name: Prune previous Go build snapshots"),
        )
        self.assertLess(
            cache_body.index("- name: Prune previous Go build snapshots"),
            cache_body.index("- name: Save Go build and test results"),
        )

        self.assertNotIn("key: go-build-${{ runner.os }}", workflow)

        ci_job = re.search(
            r"(?ms)^  ci:\n(?P<body>.*?)(?=^  [A-Za-z0-9_-]+:\n|\Z)",
            workflow,
        )
        self.assertIsNotNone(ci_job, "missing CI aggregate job")
        ci_body = ci_job.group("body")
        self.assertIn("      - ops-go-build-cache\n", ci_body)
        self.assertIn("GO_BUILD_CACHE_RESULT: ${{ needs.ops-go-build-cache.result }}", ci_body)
        self.assertIn('"ops-go-build-cache=$GO_BUILD_CACHE_RESULT"', ci_body)
        self.assertIn('"$GO_BUILD_CACHE_RESULT" != "success"', ci_body)
        for target in linux_targets:
            job_name = f"build-linux-{target}"
            env_name = f"BUILD_LINUX_{target.upper()}_RESULT"
            self.assertIn(f"      - {job_name}\n", ci_body)
            self.assertIn(f"{env_name}: ${{{{ needs.{job_name}.result }}}}", ci_body)
            self.assertIn(f'"{job_name}=${env_name}"', ci_body)
            self.assertIn(f'"${env_name}" != "success"', ci_body)

        publisher = re.search(
            r"(?ms)^  publish-k8s-images:\n(?P<body>.*?)(?=^  [A-Za-z0-9_-]+:\n|\Z)",
            workflow,
        )
        self.assertIsNotNone(publisher, "missing k8s image publisher job")
        self.assertNotIn("ops-go-build-cache", publisher.group("body"))

    def test_linux_cross_build_lanes_and_stripped_size_summary(self) -> None:
        workflow = WORKFLOW.read_text(encoding="utf-8")
        action_path = Path(__file__).parents[1] / "actions" / "linux-cross-build" / "action.yml"
        action = action_path.read_text(encoding="utf-8")
        targets = {
            "amd64": ("amd64", None, None),
            "arm64": ("arm64", None, None),
            "armv7": ("arm", 'goarm: "7"', None),
            "mips": ("mips", "gomips: softfloat", "emulator: qemu-mips"),
            "mipsle": ("mipsle", "gomips: softfloat", "emulator: qemu-mipsel"),
        }
        for target, (goarch, tuning, emulator) in targets.items():
            job_name = f"build-linux-{target}"
            job = re.search(
                rf"(?ms)^  {re.escape(job_name)}:\n(?P<body>.*?)(?=^  [A-Za-z0-9_-]+:\n|\Z)",
                workflow,
            )
            self.assertIsNotNone(job, f"missing {job_name} job")
            body = job.group("body")
            with self.subTest(target=target):
                self.assertIn(f"name: 'build: linux ({target})'", body)
                self.assertIn(
                    "build_cache_artifact_id: ${{ steps.linux_cross_build.outputs.build-cache-artifact-id }}",
                    body,
                )
                self.assertIn(
                    "build_cache_matched_key: ${{ steps.linux_cross_build.outputs.build-cache-matched-key }}",
                    body,
                )
                self.assertIn("uses: actions/checkout@v7.0.1", body)
                self.assertIn("persist-credentials: false", body)
                self.assertLess(
                    body.index("uses: actions/checkout@v7.0.1"),
                    body.index("uses: ./.github/actions/linux-cross-build"),
                )
                self.assertIn("uses: ./.github/actions/linux-cross-build", body)
                self.assertIn(f"target: {target}", body)
                self.assertIn(f"goarch: {goarch}", body)
                self.assertIn("id: linux_cross_build", body)
                if tuning is not None:
                    self.assertIn(tuning, body)
                if emulator is not None:
                    self.assertIn(emulator, body)
                    self.assertIn(
                        "smoke_result: ${{ steps.linux_cross_build.outputs.smoke-result }}",
                        body,
                    )

        self.assertNotIn("actions/checkout@", action)
        self.assertIn("build-cache-matched-key:", action)
        self.assertIn("id: restore_go_build_cache", action)
        self.assertIn('CGO_ENABLED: "0"', action)
        self.assertIn("GOOS: linux", action)
        self.assertIn("GOARCH: ${{ inputs.goarch }}", action)
        self.assertIn("GOARM: ${{ inputs.goarm }}", action)
        self.assertIn("GOMIPS: ${{ inputs.gomips }}", action)
        self.assertIn(
            "key: go-build-v2-${{ runner.os }}-"
            "${{ hashFiles('**/go.sum') }}-${{ github.run_id }}-${{ github.run_attempt }}",
            action,
        )
        self.assertIn(
            "restore-keys: go-build-v2-${{ runner.os }}-"
            "${{ hashFiles('**/go.sum') }}-",
            action,
        )
        normalized_action = " ".join(action.split())
        self.assertIn(
            'snapshot_go_build_cache.sh "$HOME/.cache/go-build" '
            '"$RUNNER_TEMP/go-build-cache-before.list"',
            normalized_action,
        )
        self.assertIn(
            'archive_go_build_cache_delta.sh "$HOME/.cache/go-build" '
            '"$RUNNER_TEMP/go-build-cache-before.list" '
            '"$RUNNER_TEMP/go-build-cache.tar" '
            '"$RUNNER_TEMP/go-build-cache-mtimes.tsv" '
            '"$RUNNER_TEMP/go-build-cache-trim-state.txt"',
            normalized_action,
        )
        self.assertIn(
            "${{ runner.temp }}/go-build-cache.tar",
            action,
        )
        self.assertIn(
            "${{ runner.temp }}/go-build-cache-mtimes.tsv",
            action,
        )
        self.assertIn(
            "${{ runner.temp }}/go-build-cache-trim-state.txt",
            action,
        )
        self.assertIn(
            'go build -trimpath -ldflags="-s -w" -o "$RUNNER_TEMP/teagramd" ./cmd/teagramd',
            action,
        )
        self.assertIn("stat -c '%s' \"$RUNNER_TEMP/teagramd\"", action)
        self.assertIn('"$GITHUB_STEP_SUMMARY"', action)
        self.assertIn("${size_bytes} bytes", action)
        self.assertIn("Install MIPS user-mode emulation", action)
        self.assertIn("qemu-user", action)
        self.assertIn("timeout --signal=TERM --kill-after=15s 180s", action)
        self.assertIn("Smoke-test MIPS startup under user-mode emulation", action)
        self.assertIn("bash .github/scripts/run-linux-qemu-smoke.sh", action)
        self.assertEqual(action.count("continue-on-error: true"), 2)
        smoke_step = re.search(
            r"(?ms)^    - name: Smoke-test MIPS startup under user-mode emulation\n"
            r"(?P<body>.*?)(?=^    - name:|\Z)",
            action,
        )
        self.assertIsNotNone(smoke_step, "MIPS smoke step is missing")
        self.assertIn("continue-on-error: true", smoke_step.group("body"))
        smoke_script = action_path.parents[2] / "scripts" / "run-linux-qemu-smoke.sh"
        self.assertIn(
            'timeout --signal=TERM --kill-after=5s "${smoke_timeout_seconds}s"',
            smoke_script.read_text(encoding="utf-8"),
        )
        self.assertIn(
            "value: ${{ steps.mips_smoke.outputs.result }}",
            action,
        )
        self.assertIn(
            "value: ${{ steps.upload_build_cache.outputs.artifact-id }}",
            action,
        )
        self.assertIn("id: upload_build_cache", action)
        self.assertIn(
            "name: go-build-cache-${{ github.run_id }}-${{ github.run_attempt }}-"
            "build-linux-${{ inputs.target }}",
            action,
        )

    def test_main_mips_smoke_ticket_route_is_a_separate_workflow(self) -> None:
        workflow = WORKFLOW.read_text(encoding="utf-8")
        publish_job = re.search(
            r"(?ms)^  ops-publish-mips-smoke-results:\n"
            r"(?P<body>.*?)(?=^  [A-Za-z0-9_-]+:\n|\Z)",
            workflow,
        )
        self.assertIsNotNone(publish_job, "MIPS smoke result publisher is missing")
        publish_body = publish_job.group("body")
        self.assertIn("name: 'ops: publish-mips-smoke-results'", publish_body)
        self.assertIn("needs.build-linux-mips.outputs.smoke_result", publish_body)
        self.assertIn("needs.build-linux-mipsle.outputs.smoke_result", publish_body)
        self.assertIn("needs.build-linux-mips.result", publish_body)
        self.assertIn("needs.build-linux-mipsle.result", publish_body)
        self.assertIn("actions/upload-artifact@v7.0.1", publish_body)
        self.assertIn(
            "mips-smoke-results-${{ github.run_id }}-${{ github.run_attempt }}",
            publish_body,
        )
        self.assertIn("continue-on-error: true", publish_body)

        ci_job = re.search(
            r"(?ms)^  ci:\n(?P<body>.*?)(?=^  [A-Za-z0-9_-]+:\n|\Z)",
            workflow,
        )
        self.assertIsNotNone(ci_job, "missing CI aggregate job")
        self.assertNotIn("ops-publish-mips-smoke-results", ci_job.group("body"))

        route_workflow = (WORKFLOW.parent / "mips-smoke-ticket-route.yml").read_text(
            encoding="utf-8"
        )
        self.assertIn("workflows: [CI]", route_workflow)
        self.assertIn("types: [completed]", route_workflow)
        self.assertIn("branches: [main]", route_workflow)
        self.assertIn("workflow_dispatch:", route_workflow)
        self.assertIn("issue:", route_workflow)
        self.assertIn("leave empty to verify separate ticket creation", route_workflow)
        self.assertIn("default: ''", route_workflow)
        self.assertIn("run-name: ${{ inputs.issue", route_workflow)
        self.assertIn("probe_smoke_failure:", route_workflow)
        self.assertIn("normal workflow failure handoff", route_workflow)
        self.assertIn("github.ref == 'refs/heads/main'", route_workflow)
        self.assertIn("Generate the intentional route probe result", route_workflow)
        self.assertIn("mips=timed-out\\nmipsle=passed\\nmips_build=success", route_workflow)
        self.assertIn("mipsle_build=success\\ncommit=%s\\n", route_workflow)
        self.assertIn("workflow_run.conclusion == 'success'", route_workflow)
        self.assertIn("workflow_run.conclusion == 'failure'", route_workflow)
        self.assertIn("workflow_run.event == 'push'", route_workflow)
        self.assertIn("workflow_run.head_branch == 'main'", route_workflow)
        self.assertIn("github.event.workflow_run.id", route_workflow)
        self.assertIn(
            "Check whether CI run has the MIPS smoke publisher", route_workflow
        )
        self.assertIn(
            "actions/runs/$RUN_ID/jobs?filter=all&per_page=100", route_workflow
        )
        self.assertIn("check_mips_smoke_publisher.py", route_workflow)
        self.assertIn("steps.publisher.outputs.available == 'true'", route_workflow)
        self.assertNotIn("github.event.workflow_run.head_sha", route_workflow)
        self.assertIn("gh api --paginate --slurp", route_workflow)
        self.assertIn(
            "actions/runs/$RUN_ID/artifacts?per_page=100",
            route_workflow,
        )
        self.assertIn("select_mips_smoke_artifact.py", route_workflow)
        self.assertIn("steps.select_smoke_artifact.outputs.name", route_workflow)
        self.assertNotIn("github.event.workflow_run.run_attempt", route_workflow)
        self.assertIn("route-main-mips-smoke-failure.sh", route_workflow)
        self.assertNotIn("continue-on-error", route_workflow)

        deploy_workflow = (WORKFLOW.parent / "deploy.yml").read_text(encoding="utf-8")
        self.assertIn("workflows: [CI]", deploy_workflow)
        deploy_job = re.search(
            r"(?ms)^  deploy-server:\n(?P<body>.*?)(?=^  [A-Za-z0-9_-]+:\n|\Z)",
            deploy_workflow,
        )
        self.assertIsNotNone(deploy_job, "production deploy job is missing")
        self.assertIn(
            "github.event.workflow_run.conclusion == 'success'",
            deploy_job.group("body"),
        )
        self.assertNotIn("MIPS smoke ticket route", deploy_workflow)

        route_script = Path(__file__).with_name("route-main-mips-smoke-failure.sh")
        self.assertIn(
            "category: phase-failure; phase: qemu-startup",
            route_script.read_text(encoding="utf-8"),
        )

    def test_e2e_admin_go_module_cache_save_is_best_effort_and_uses_resolved_key(
        self,
    ) -> None:
        workflow = WORKFLOW.read_text(encoding="utf-8")
        job = re.search(
            r"(?ms)^  test-e2e-admin:\n(?P<body>.*?)(?=^  [A-Za-z0-9_-]+:\n|\Z)",
            workflow,
        )
        self.assertIsNotNone(job, "missing e2e-admin job")
        body = job.group("body")

        key_step = re.search(
            r"(?ms)^      - name: Resolve Go module cache key\n"
            r"(?P<body>.*?)(?=^      - name:|\Z)",
            body,
        )
        self.assertIsNotNone(key_step, "Go module cache key is not captured before tests")
        self.assertIn("hashFiles('**/go.sum')", key_step.group("body"))
        self.assertIn('echo "key=$GO_MODULE_CACHE_KEY" >>"$GITHUB_OUTPUT"', key_step.group("body"))

        restore = re.search(
            r"(?ms)^      - name: Restore Go modules\n"
            r"(?P<body>.*?)(?=^      - name:|\Z)",
            body,
        )
        self.assertIsNotNone(restore, "Go module restore step is missing")
        self.assertIn("id: go-modules-cache", restore.group("body"))
        self.assertIn("uses: actions/cache/restore@v6.1.0", restore.group("body"))
        self.assertIn("continue-on-error: true", restore.group("body"))
        self.assertIn("key: ${{ steps.go-modules-key.outputs.key }}", restore.group("body"))

        save = re.search(
            r"(?ms)^      - name: Save Go modules cache\n"
            r"(?P<body>.*?)(?=^      - name:|\Z)",
            body,
        )
        self.assertIsNotNone(save, "Go module cache save step is missing")
        save_body = save.group("body")
        self.assertIn("continue-on-error: true", save_body)
        self.assertIn("uses: actions/cache/save@v6.1.0", save_body)
        self.assertIn("key: ${{ steps.go-modules-key.outputs.key }}", save_body)
        self.assertIn("steps.go-modules-cache.outputs.cache-hit != 'true'", save_body)
        self.assertLess(body.index("- name: Run Playwright tests"), body.index("- name: Save Go modules cache"))
        self.assertNotIn("hashFiles('**/go.sum')", save_body)

    def test_e2e_admin_go_build_cache_restores_from_go_sum_prefix_without_save(
        self,
    ) -> None:
        workflow = WORKFLOW.read_text(encoding="utf-8")
        job = re.search(
            r"(?ms)^  test-e2e-admin:\n(?P<body>.*?)(?=^  [A-Za-z0-9_-]+:\n|\Z)",
            workflow,
        )
        self.assertIsNotNone(job, "missing e2e-admin job")
        body = job.group("body")

        restore = re.search(
            r"(?ms)^      - name: Restore Go build cache\n"
            r"(?P<body>.*?)(?=^      - name:|\Z)",
            body,
        )
        self.assertIsNotNone(restore, "Go build cache restore step is missing")
        restore_body = restore.group("body")
        self.assertIn("uses: actions/cache/restore@v6.1.0", restore_body)
        self.assertIn("path: ~/.cache/go-build", restore_body)
        self.assertIn(
            "key: go-build-v2-${{ runner.os }}-"
            "${{ hashFiles('**/go.sum') }}-${{ github.run_id }}-${{ github.run_attempt }}",
            restore_body,
        )
        self.assertIn(
            "restore-keys: go-build-v2-${{ runner.os }}-"
            "${{ hashFiles('**/go.sum') }}-",
            restore_body,
        )
        self.assertEqual(body.count("path: ~/.cache/go-build"), 1)

    def test_repeated_main_saves_keep_one_go_build_snapshot(self) -> None:
        caches = [
            {"id": 10, "key": "go-build-Linux-old-hash-1-1", "ref": "refs/heads/main"},
            {"id": 11, "key": "go-build-Linux-pr-hash-2-1", "ref": "refs/pull/905/merge"},
            {"id": 12, "key": "sticker-bundle-v1", "ref": "refs/heads/main"},
            {"id": 13, "key": "teagram-fixture-v1", "ref": "refs/heads/main"},
            {"id": 14, "key": "perf-fixture-v1", "ref": "refs/heads/main"},
        ]

        def fake_gh(args: list[str], **kwargs: object) -> subprocess.CompletedProcess[str]:
            if args[1] == "api" and "--paginate" in args:
                return subprocess.CompletedProcess(
                    args, 0, json.dumps([{"actions_caches": caches}]), ""
                )
            if args[1] == "api" and "DELETE" in args:
                cache_id = int(args[-1].rsplit("/", 1)[1])
                caches[:] = [cache for cache in caches if cache["id"] != cache_id]
                return subprocess.CompletedProcess(args, 0, "", "")
            self.fail(f"unexpected gh command: {args}")

        environment = {
            "GITHUB_REPOSITORY": "teagramhq/teagram-server",
            "GITHUB_REF": "refs/heads/main",
            "RUNNER_OS": "Linux",
        }
        with mock.patch.dict("os.environ", environment), mock.patch.object(
            prune_go_build_cache.subprocess, "run", side_effect=fake_gh
        ):
            for run_number in range(1, 5):
                current_key = f"go-build-v2-Linux-hash-{run_number}-{run_number}"
                with mock.patch.dict("os.environ", {"GO_BUILD_CACHE_KEY": current_key}):
                    prune_go_build_cache.main()
                caches.append(
                    {
                        "id": 100 + run_number,
                        "key": current_key,
                        "ref": "refs/heads/main",
                    }
                )

                main_go_keys = [
                    cache["key"]
                    for cache in caches
                    if cache["ref"] == "refs/heads/main"
                    and cache["key"].startswith(("go-build-Linux-", "go-build-v2-Linux-"))
                ]
                self.assertEqual(main_go_keys, [current_key])
                cache_keys = [cache["key"] for cache in caches]
                self.assertIn("go-build-Linux-pr-hash-2-1", cache_keys)
                self.assertIn("sticker-bundle-v1", cache_keys)
                self.assertIn("teagram-fixture-v1", cache_keys)
                self.assertIn("perf-fixture-v1", cache_keys)


if __name__ == "__main__":
    unittest.main()
