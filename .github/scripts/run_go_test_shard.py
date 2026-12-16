#!/usr/bin/env python3
"""Run one stable shard of a Go package's test entrypoints."""

from __future__ import annotations

import argparse
import hashlib
import json
import re
import subprocess
import sys


def shard_index(test_name: str, shard_count: int, package: str = "") -> int:
    if shard_count < 1:
        raise ValueError("shard count must be positive")

    if package == "./internal/store" and shard_count == 5:
        # This million-row PostgreSQL fixture took 306s in CI; reserve one
        # shard for it and distribute the remaining store tests across four.
        if test_name == "TestHotQueryPlansAtScale":
            return 4
        shard_count = 4

    digest = hashlib.sha256(test_name.encode("utf-8")).digest()
    return int.from_bytes(digest[:8], "big") % shard_count


def shard_test_names(
    test_names: list[str],
    shard_number: int,
    shard_count: int,
    skip_pattern: str = "",
    package: str = "",
) -> list[str]:
    if shard_count < 1 or not 1 <= shard_number <= shard_count:
        raise ValueError("shard number must be between 1 and the shard count")

    skipped = re.compile(skip_pattern) if skip_pattern else None
    return sorted(
        name
        for name in test_names
        if (skipped is None or skipped.fullmatch(name) is None)
        and shard_index(name, shard_count, package) == shard_number - 1
    )


def test_pattern(test_names: list[str]) -> str:
    if not test_names:
        return r"^$"
    return "^(" + "|".join(re.escape(name) for name in test_names) + ")$"


def completed_test_timing(event: dict[str, object]) -> tuple[str | None, float] | None:
    if event.get("Action") != "pass":
        return None

    elapsed = event.get("Elapsed")
    if not isinstance(elapsed, (int, float)) or isinstance(elapsed, bool):
        return None

    test_name = event.get("Test")
    if test_name is not None and (not isinstance(test_name, str) or "/" in test_name):
        return None
    return test_name, float(elapsed)


def list_test_names(package: str) -> list[str]:
    command = [
        "go",
        "test",
        "-race",
        "-timeout",
        "25m",
        "-list",
        r"^(Test|Example|Fuzz)",
        package,
    ]
    result = subprocess.run(command, check=False, capture_output=True, text=True)
    if result.returncode != 0:
        sys.stderr.write(result.stdout)
        sys.stderr.write(result.stderr)
        raise RuntimeError(f"could not list Go tests for {package}")

    names = {
        line
        for line in result.stdout.splitlines()
        if line.startswith(("Test", "Example", "Fuzz"))
    }
    if not names:
        raise RuntimeError(f"no test entrypoints found in {package}")
    return sorted(names)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--package", required=True)
    parser.add_argument("--shard-number", required=True, type=int)
    parser.add_argument("--shard-count", required=True, type=int)
    parser.add_argument("--skip-pattern", default="")
    args = parser.parse_args()

    try:
        discovered = list_test_names(args.package)
        selected = shard_test_names(
            discovered,
            args.shard_number,
            args.shard_count,
            args.skip_pattern,
            args.package,
        )
    except (re.error, RuntimeError, ValueError) as error:
        print(f"go test shard setup failed: {error}", file=sys.stderr)
        return 1

    eligible_count = sum(
        1
        for name in discovered
        if not args.skip_pattern or re.fullmatch(args.skip_pattern, name) is None
    )
    print(
        f"{args.package}: shard {args.shard_number}/{args.shard_count} "
        f"runs {len(selected)} of {eligible_count} eligible test entrypoints"
    )

    command = [
        "go",
        "test",
        "-race",
        "-count=1",
        "-timeout",
        "25m",
        "-json",
    ]
    if args.skip_pattern:
        command.extend(("-skip", args.skip_pattern))
    command.extend(("-run", test_pattern(selected), args.package))
    result = subprocess.Popen(command, stdout=subprocess.PIPE, text=True)
    test_timings: list[tuple[str, float]] = []
    package_summary: tuple[str, float] | None = None
    if result.stdout is None:
        raise RuntimeError("could not read Go test output")

    for line in result.stdout:
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            sys.stdout.write(line)
            continue

        output = event.get("Output")
        if isinstance(output, str):
            is_package_ok = event.get("Test") is None and output.startswith("ok  ")
            if not is_package_ok:
                sys.stdout.write(output)

        timing = completed_test_timing(event)
        if timing is None:
            continue
        test_name, elapsed = timing
        if test_name is None:
            package_name = event.get("Package")
            if isinstance(package_name, str):
                package_summary = package_name, elapsed
        else:
            test_timings.append((test_name, elapsed))

    returncode = result.wait()
    if package_summary is not None:
        package_name, elapsed = package_summary
        print(f"ok  \t{package_name}\t{elapsed:.3f}s")
    if test_timings:
        print(f"{args.package}: slowest test entrypoints in this shard:")
        for test_name, elapsed in sorted(test_timings, key=lambda item: item[1], reverse=True)[:20]:
            print(f"  {elapsed:.3f}s {test_name}")
    return returncode


if __name__ == "__main__":
    raise SystemExit(main())
