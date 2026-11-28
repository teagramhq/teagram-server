#!/usr/bin/env python3
"""Tests for the committed-source reader used by smoke diagnostics."""

from __future__ import annotations

import importlib.util
import subprocess
import sys
import unittest
from pathlib import Path
from unittest.mock import patch


SCRIPT = Path(__file__).with_name("smoke-diagnostics.py")
SPEC = importlib.util.spec_from_file_location("smoke_diagnostics", SCRIPT)
if SPEC is None or SPEC.loader is None:
    raise RuntimeError("could not load smoke-diagnostics.py")
smoke_diagnostics = importlib.util.module_from_spec(SPEC)
sys.modules[SPEC.name] = smoke_diagnostics
SPEC.loader.exec_module(smoke_diagnostics)


def blob(contents: bytes) -> bytes:
    header = b"a" * 40 + b" blob " + str(len(contents)).encode() + b"\n"
    return header + contents + b"\n"


class SourceTreeTests(unittest.TestCase):
    def test_source_tree_reads_all_committed_files_in_one_batch(self) -> None:
        paths = ["test/e2e/a.go", "test/e2e/nested/b_test.go"]
        first = b"package e2e\n\nfunc TestSmoke(t *testing.T) {\n}\n"
        second = b"package e2e\n\nfunc helper() {}\n"
        result = subprocess.CompletedProcess(
            args=[], returncode=0, stdout=blob(first) + blob(second), stderr=b""
        )

        with (
            patch.object(smoke_diagnostics, "source_paths", return_value=paths),
            patch.object(smoke_diagnostics.subprocess, "run", return_value=result) as run,
        ):
            tree = smoke_diagnostics.source_tree("/repo")

        self.assertIsNotNone(tree)
        assert tree is not None
        self.assertEqual(tree.paths, tuple(paths))
        self.assertEqual(tree.source_lines[paths[0]], first.decode().splitlines())
        self.assertEqual(tree.source_lines[paths[1]], second.decode().splitlines())
        run.assert_called_once()
        self.assertEqual(
            run.call_args.args[0], ["git", "-C", "/repo", "cat-file", "--batch"]
        )
        self.assertEqual(
            run.call_args.kwargs["input"],
            b"HEAD:test/e2e/a.go\nHEAD:test/e2e/nested/b_test.go\n",
        )

    def test_source_tree_rejects_a_truncated_batch(self) -> None:
        paths = ["test/e2e/a.go"]
        result = subprocess.CompletedProcess(
            args=[], returncode=0, stdout=b"a" * 40 + b" blob 30\nshort", stderr=b""
        )

        with (
            patch.object(smoke_diagnostics, "source_paths", return_value=paths),
            patch.object(smoke_diagnostics.subprocess, "run", return_value=result),
        ):
            self.assertIsNone(smoke_diagnostics.source_tree("/repo"))


if __name__ == "__main__":
    unittest.main()
