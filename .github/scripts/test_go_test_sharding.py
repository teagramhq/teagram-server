#!/usr/bin/env python3

from __future__ import annotations

import collections
import re
import unittest

from run_go_test_shard import shard_test_names, test_pattern


class GoTestShardingTests(unittest.TestCase):
    def test_each_eligible_test_is_assigned_to_one_shard(self) -> None:
        names = [
            "TestStoreRead",
            "TestStoreWrite",
            "TestStoreDelete",
            "ExampleStore_query",
            "FuzzStoreDecode",
            "TestFleetSnapshotCountsExactlyAtCapAndDisablesDistinctAboveIt",
        ]
        skip_pattern = "TestFleetSnapshotCountsExactlyAtCapAndDisablesDistinctAboveIt"
        assignments = [
            name
            for shard_number in range(1, 6)
            for name in shard_test_names(names, shard_number, 5, skip_pattern)
        ]

        self.assertEqual(
            collections.Counter(assignments),
            collections.Counter(name for name in names if name != skip_pattern),
        )

    def test_new_test_is_assigned_without_a_workflow_mapping(self) -> None:
        names = ["TestStoreRead", "TestStoreWrite", "TestAddedLater"]
        assignments = [
            name
            for shard_number in range(1, 6)
            for name in shard_test_names(names, shard_number, 5)
        ]

        self.assertEqual(collections.Counter(assignments), collections.Counter(names))

    def test_run_pattern_selects_only_assigned_top_level_tests(self) -> None:
        names = ["TestStoreRead", "TestStoreWrite"]
        pattern = re.compile(test_pattern(names))

        self.assertTrue(pattern.fullmatch("TestStoreRead"))
        self.assertFalse(pattern.fullmatch("TestStoreDelete"))


if __name__ == "__main__":
    unittest.main()
