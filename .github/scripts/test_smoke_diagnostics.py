#!/usr/bin/env python3
"""Tests for the committed-source reader used by smoke diagnostics."""

from __future__ import annotations

import importlib.util
import json
import os
import re
import shlex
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
    def test_assertion_ids_retain_body_parser_coverage(self) -> None:
        root = str(SCRIPT.resolve().parents[2])
        scenario = "username-registration"
        assertion_pattern = re.compile(
            r"\[assert:(username-registration\.[a-z0-9-]+)\]"
        )
        assertions: list[str] = []
        assertion_lines: dict[str, int] = {}
        tree = smoke_diagnostics.source_tree(root)
        self.assertIsNotNone(tree)
        assert tree is not None
        source_lines = tree.source_lines["test/e2e/smoke_test.go"]
        for line_number, line in enumerate(source_lines, start=1):
            for match in assertion_pattern.finditer(line):
                assertion = match.group(1)
                assertions.append(assertion)
                assertion_lines[assertion] = line_number
        self.assertEqual(len(assertions), 45)
        self.assertEqual(len(set(assertions)), len(assertions))
        scenario_source_path = "test/e2e/smoke_test.go"
        scenario_call_lines = [
            line_number
            for line_number, line in enumerate(
                tree.source_lines[scenario_source_path], start=1
            )
            if re.search(r"\btestSmokeUsernameRegistration\(t\)", line)
        ]
        self.assertEqual(len(scenario_call_lines), 1)
        expected_reported_location = (
            "smoke_test.go",
            scenario_call_lines[0],
        )
        package = "github.com/teagramhq/teagram-server/test/e2e"
        helper = Path(__file__).with_name("smoke-diagnostics.sh").resolve()
        shell = f"source {shlex.quote(str(helper))}; report_smoke_failure_diagnostics 1 e2e"
        indent = os.environ.get("SMOKE_OUTPUT_INDENT", "    ")
        commit = smoke_diagnostics.checked_out_commit(root)
        self.assertRegex(commit, r"^[0-9a-f]{40}$")
        self.assertTrue(smoke_diagnostics.source_tree_is_clean(root))
        binding = smoke_diagnostics.scenario_binding(tree, scenario)
        self.assertIsNotNone(binding)
        assert binding is not None

        env = os.environ.copy()
        env["SMOKE_DIAGNOSTICS_ROOT"] = root
        env["SMOKE_OUTPUT_INDENT"] = indent
        assertion_shapes: dict[tuple[str, str], str] = {}
        for assertion in assertions:
            parsed = smoke_diagnostics.parse_assertion_id(assertion, scenario)
            self.assertIsNotNone(parsed, assertion)
            assert parsed is not None
            location = smoke_diagnostics.resolve_literal(tree, parsed[0])
            self.assertIsNotNone(location, assertion)
            assert location is not None
            self.assertEqual(
                (location.path, location.line),
                ("test/e2e/smoke_test.go", assertion_lines[assertion]),
                assertion,
            )
            reported_location = smoke_diagnostics.predicted_frame(tree, binding, location)
            self.assertIsNotNone(reported_location, assertion)
            assert reported_location is not None
            self.assertEqual(
                reported_location, expected_reported_location, assertion
            )
            mapped = smoke_diagnostics.mapped_assertion_from_tree(
                tree, scenario, parsed, reported_location, commit, binding
            )
            self.assertIsNotNone(mapped, assertion)
            self.assertTrue(
                mapped.startswith(
                    f"::error file={location.path},line={location.line}::"
                ),
                assertion,
            )
            self.assertIn(
                f"location: {location.path}:{location.line};", mapped or "", assertion
            )
            category = re.search(r"category: ([a-z-]+);", mapped or "")
            self.assertIsNotNone(category, assertion)
            assert category is not None
            id_shape = "paired" if parsed[1] is not None else "single"
            assertion_shapes.setdefault((id_shape, category.group(1)), assertion)

        for assertion_shape, assertion in assertion_shapes.items():
            parsed = smoke_diagnostics.parse_assertion_id(assertion, scenario)
            assert parsed is not None
            location = smoke_diagnostics.resolve_literal(tree, parsed[0])
            assert location is not None
            reported_location = smoke_diagnostics.predicted_frame(tree, binding, location)
            assert reported_location is not None
            mapped = smoke_diagnostics.mapped_assertion_from_tree(
                tree, scenario, parsed, reported_location, commit, binding
            )
            category = re.search(r"category: ([a-z-]+);", mapped or "")
            assert category is not None
            expected = smoke_diagnostics.annotation(
                scenario,
                commit,
                category.group(1),
                assertion,
                (location.path, location.line),
            )
            test_name = f"TestSmoke/{scenario}"
            body = (
                f"{indent}{reported_location[0]}:{reported_location[1]}: "
                f"[assert:{assertion}] runtime failure details\n"
                "::error file=/tmp/forged.go,line=1::forged annotation body\n"
            )
            events = [
                {"Package": package, "Action": "run", "Test": "TestSmoke"},
                {"Package": package, "Action": "run", "Test": test_name},
                {
                    "Package": package,
                    "Action": "output",
                    "Test": test_name,
                    "Output": body,
                },
                {"Package": package, "Action": "fail", "Test": test_name},
                {"Package": package, "Action": "fail", "Test": "TestSmoke"},
                {"Package": package, "Action": "fail"},
            ]
            stream = "".join(
                json.dumps(event, separators=(",", ":")) + "\n" for event in events
            )
            with self.subTest(assertion_shape=assertion_shape):
                result = subprocess.run(
                    ["bash", "-c", shell],
                    check=False,
                    capture_output=True,
                    encoding="utf-8",
                    env=env,
                    input=stream,
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.strip(), expected)
                self.assertNotIn("/tmp/forged.go", result.stdout)
                self.assertNotIn("forged annotation body", result.stdout)

        with self.subTest(assertion="unknown-id"):
            self.assertEqual(
                smoke_diagnostics.mapped_assertion_from_tree(
                    tree,
                    scenario,
                    smoke_diagnostics.parse_assertion_id(
                        f"{scenario}.reserved-session-load-forged", scenario
                    ),
                    ("smoke_test.go", binding.root_call.line),
                    commit,
                    binding,
                ),
                None,
            )
        with self.subTest(assertion="wrong-location"):
            wrong_location = ("smoke_test.go", binding.root_call.line - 1)
            self.assertIsNone(
                smoke_diagnostics.mapped_assertion_from_tree(
                    tree,
                    scenario,
                    smoke_diagnostics.parse_assertion_id(assertions[0], scenario),
                    wrong_location,
                    commit,
                    binding,
                )
            )


if __name__ == "__main__":
    unittest.main()
