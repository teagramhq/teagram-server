#!/usr/bin/env python3
"""Run one stable shard of a Go package's test entrypoints."""

from __future__ import annotations

import argparse
import hashlib
import re
import subprocess
import sys


def shard_index(test_name: str, shard_count: int) -> int:
    if shard_count < 1:
        raise ValueError("shard count must be positive")
    digest = hashlib.sha256(test_name.encode("utf-8")).digest()
    return int.from_bytes(digest[:8], "big") % shard_count


def shard_test_names(
    test_names: list[str],
    shard_number: int,
    shard_count: int,
    skip_pattern: str = "",
) -> list[str]:
    if shard_count < 1 or not 1 <= shard_number <= shard_count:
        raise ValueError("shard number must be between 1 and the shard count")

    skipped = re.compile(skip_pattern) if skip_pattern else None
    return sorted(
        name
        for name in test_names
        if (skipped is None or skipped.fullmatch(name) is None)
        and shard_index(name, shard_count) == shard_number - 1
    )


def test_pattern(test_names: list[str]) -> str:
    if not test_names:
        return r"^$"
    return "^(" + "|".join(re.escape(name) for name in test_names) + ")$"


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
        if line.startswith(("Test", "Example", "Fuzz")) and line.isidentifier()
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
    ]
    if args.skip_pattern:
        command.extend(("-skip", args.skip_pattern))
    command.extend(("-run", test_pattern(selected), args.package))
    return subprocess.run(command, check=False).returncode


if __name__ == "__main__":
    raise SystemExit(main())
