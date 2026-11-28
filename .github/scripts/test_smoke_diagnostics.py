#!/usr/bin/env python3
"""Tests for the committed-source reader used by smoke diagnostics."""

from __future__ import annotations

import importlib.util
import re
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

    def test_source_literal_index_ignores_comments_and_keeps_duplicates(self) -> None:
        tree = smoke_diagnostics.SourceTree(
            paths=("test.go",),
            source_lines={
                "test.go": [
                    'const id = "a.b" // a.c',
                    "const raw = `a-d`",
                    'const duplicate = "a.e/a.e"',
                ]
            },
            code_lines={},
            functions=(),
        )

        locations = tree.source_literal_locations
        self.assertEqual(locations["a.b"], (("test.go", 1),))
        self.assertNotIn("a.c", locations)
        self.assertEqual(locations["a-d"], (("test.go", 2),))
        self.assertEqual(
            locations["a.e"], (("test.go", 3), ("test.go", 3))
        )
        self.assertIs(locations, tree.source_literal_locations)


class UsernameRegistrationAttributionTests(unittest.TestCase):
    def test_committed_assertion_ids_share_one_source_tree_index(self) -> None:
        root = SCRIPT.resolve().parents[2]
        source_path = root / "test/e2e/smoke_test.go"
        source = source_path.read_text(encoding="utf-8")
        scenario = "username-registration"
        assertion_pattern = re.compile(
            r"\[assert:(username-registration\.[a-z0-9-]+)\]"
        )
        assertions: list[str] = []
        assertion_lines: dict[str, list[int]] = {}
        for line_number, line in enumerate(source.splitlines(), start=1):
            for match in assertion_pattern.finditer(line):
                assertion = match.group(1)
                assertions.append(assertion)
                assertion_lines.setdefault(assertion, []).append(line_number)
        self.assertEqual(len(assertions), 45)
        self.assertEqual(len(set(assertions)), len(assertions))

        call_lines = [
            line_number
            for line_number, line in enumerate(source.splitlines(), start=1)
            if "testSmokeUsernameRegistration(t)" in line
        ]
        self.assertEqual(len(call_lines), 1)
        call_line = call_lines[0]
        package = "github.com/teagramhq/teagram-server/test/e2e"
        commit = smoke_diagnostics.checked_out_commit(str(root))
        self.assertRegex(commit, r"^[0-9a-f]{40}$")
        tree = smoke_diagnostics.source_tree(str(root))
        self.assertIsNotNone(tree)
        self.assertTrue(smoke_diagnostics.source_tree_is_clean(str(root)))
        assert tree is not None
        binding = smoke_diagnostics.scenario_binding(tree, scenario)
        self.assertIsNotNone(binding)
        assert binding is not None

        for assertion in assertions:
            self.assertEqual(len(assertion_lines[assertion]), 1, assertion)
            assertion_line = assertion_lines[assertion][0]
            expected = smoke_diagnostics.annotation(
                scenario,
                commit,
                "assertion",
                assertion,
                ("test/e2e/smoke_test.go", assertion_line),
            )
            with self.subTest(assertion=assertion):
                self.assertEqual(
                    smoke_diagnostics.mapped_assertion_from_tree(
                        tree,
                        scenario,
                        smoke_diagnostics.parse_assertion_id(assertion, scenario),
                        ("smoke_test.go", call_line),
                        commit,
                        binding,
                    ),
                    expected,
                )

        first_assertion_line = assertion_lines[assertions[0]][0]
        with (
            patch.object(
                smoke_diagnostics, "source_tree", return_value=tree
            ) as load_tree,
            patch.object(smoke_diagnostics, "source_tree_is_clean", return_value=True),
            patch.object(smoke_diagnostics, "scenario_binding", return_value=binding),
        ):
            mapped = smoke_diagnostics.mapped_assertion(
                str(root), scenario, assertions[0], ("smoke_test.go", call_line), commit
            )
        self.assertEqual(
            mapped,
            smoke_diagnostics.annotation(
                scenario,
                commit,
                "assertion",
                assertions[0],
                ("test/e2e/smoke_test.go", first_assertion_line),
            ),
        )
        load_tree.assert_called_once_with(str(root))

        with self.subTest(assertion="unknown-id"):
            self.assertEqual(
                smoke_diagnostics.mapped_assertion_from_tree(
                    tree,
                    scenario,
                    smoke_diagnostics.parse_assertion_id(
                        f"{scenario}.reserved-session-load-forged", scenario
                    ),
                    ("smoke_test.go", call_line),
                    commit,
                    binding,
                ),
                None,
            )
        with self.subTest(assertion="wrong-location"):
            self.assertIsNone(
                smoke_diagnostics.mapped_assertion_from_tree(
                    tree,
                    scenario,
                    smoke_diagnostics.parse_assertion_id(assertions[0], scenario),
                    ("smoke_test.go", call_line - 1),
                    commit,
                    binding,
                )
            )


if __name__ == "__main__":
    unittest.main()
