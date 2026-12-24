#!/usr/bin/env python3

from __future__ import annotations

import collections
import os
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

from run_go_test_shard import completed_test_timing, shard_test_names, test_pattern


REPO_ROOT = Path(__file__).resolve().parents[2]
SHARD_RUNNER = Path(__file__).with_name("run_go_test_shard.py")


class GoTestShardingTests(unittest.TestCase):
    def test_completed_test_timing_ignores_subtests_and_non_pass_events(self) -> None:
        self.assertEqual(
            completed_test_timing({"Action": "pass", "Test": "TestSlow", "Elapsed": 7.25}),
            ("TestSlow", 7.25),
        )
        self.assertIsNone(
            completed_test_timing({"Action": "pass", "Test": "TestSlow/subtest", "Elapsed": 7.25})
        )
        self.assertIsNone(
            completed_test_timing({"Action": "run", "Test": "TestSlow", "Elapsed": 7.25})
        )
        self.assertEqual(
            completed_test_timing(
                {"Action": "pass", "Package": "example/internal/store", "Elapsed": 10}
            ),
            (None, 10.0),
        )

    def test_hot_store_scale_test_has_a_dedicated_shard(self) -> None:
        names = [
            "TestHotQueryPlansAtScale",
            "TestStoreRead",
            "TestStoreWrite",
            "TestStoreDelete",
        ]
        assignments = [
            shard_test_names(names, shard_number, 5, package="./internal/store")
            for shard_number in range(1, 6)
        ]

        self.assertEqual(assignments[4], ["TestHotQueryPlansAtScale"])
        self.assertCountEqual(
            [name for shard in assignments[:4] for name in shard],
            names[1:],
        )

    def test_each_eligible_test_is_assigned_to_one_shard(self) -> None:
        names = [
            "TestStoreRead",
            "TestStoreWrite",
            "TestStoreDelete",
            "TestHotQueryPlansAtScale",
            "ExampleStore_query",
            "FuzzStoreDecode",
            "TestFleetSnapshotCountsExactlyAtCapAndDisablesDistinctAboveIt",
        ]
        skip_pattern = "TestFleetSnapshotCountsExactlyAtCapAndDisablesDistinctAboveIt"
        assignments = [
            name
            for shard_number in range(1, 6)
            for name in shard_test_names(
                names,
                shard_number,
                5,
                skip_pattern,
                package="./internal/store",
            )
        ]

        self.assertEqual(
            collections.Counter(assignments),
            collections.Counter(name for name in names if name != skip_pattern),
        )

    def test_new_unicode_test_runs_and_fails_in_exactly_one_shard(self) -> None:
        test_name = "TestAddedLaterﷺ"
        source = f'''package shardprobe

import "testing"

func {test_name}(t *testing.T) {{
	t.Fatal("new test must fail")
}}
'''
        with tempfile.TemporaryDirectory(prefix="go-test-shard-", dir=REPO_ROOT) as temporary:
            package = Path(temporary)
            (package / "shard_test.go").write_text(source, encoding="utf-8")
            package_arg = f"./{package.relative_to(REPO_ROOT)}"
            results = [
                subprocess.run(
                    [
                        sys.executable,
                        str(SHARD_RUNNER),
                        "--package",
                        package_arg,
                        "--shard-number",
                        str(shard_number),
                        "--shard-count",
                        "5",
                    ],
                    cwd=REPO_ROOT,
                    capture_output=True,
                    text=True,
                    timeout=120,
                    check=False,
                )
                for shard_number in range(1, 6)
            ]

        failed_shards = [
            shard_number
            for shard_number, result in enumerate(results, start=1)
            if result.returncode != 0
        ]
        self.assertEqual(len(failed_shards), 1)
        failed_shard = failed_shards[0]
        failed_output = results[failed_shard - 1].stdout + results[failed_shard - 1].stderr
        self.assertIn("runs 1 of 1 eligible test entrypoints", failed_output)
        self.assertIn(f"--- FAIL: {test_name} ", failed_output)
        for shard_number, result in enumerate(results, start=1):
            if shard_number == failed_shard:
                continue
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertIn("runs 0 of 1 eligible test entrypoints", result.stdout)

    def test_sqlite_lane_leaves_the_sharded_package_to_its_shards(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            fake_go = Path(temporary) / "go"
            fake_go.write_text(
                "#!/bin/sh\n"
                'if [ "$1" = list ]; then\n'
                "  printf '%s\\n' m/internal/store m/internal/store/dbsqlite m/internal/store/sqlite\n"
                "else\n"
                '  echo "$@"\n'
                "fi\n",
                encoding="utf-8",
            )
            fake_go.chmod(0o755)
            result = subprocess.run(
                ["make", "--no-print-directory", "-s", "test-sqlite"],
                cwd=REPO_ROOT,
                env={**os.environ, "PATH": f"{temporary}{os.pathsep}{os.environ['PATH']}"},
                capture_output=True,
                text=True,
                timeout=60,
                check=False,
            )

        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(
            result.stdout.split(),
            ["test", "-race", "-count=1", "-timeout", "20m", "m/internal/store", "m/internal/store/dbsqlite"],
        )
        # The excluded package must stay covered by the shard matrix.
        workflow = (REPO_ROOT / ".github/workflows/ci.yml").read_text(encoding="utf-8")
        self.assertIn("package: [store, sqlite]", workflow)
        self.assertIn("|| './internal/store/sqlite' }}", workflow)

    def test_run_pattern_selects_only_assigned_top_level_tests(self) -> None:
        names = ["TestStoreRead", "TestStoreWrite"]
        pattern = re.compile(test_pattern(names))

        self.assertTrue(pattern.fullmatch("TestStoreRead"))
        self.assertFalse(pattern.fullmatch("TestStoreDelete"))


if __name__ == "__main__":
    unittest.main()
