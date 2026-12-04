#!/usr/bin/env python3
"""Apply Go build cache mtimes and trim state recorded by build workers."""

from __future__ import annotations

import argparse
from decimal import Decimal, InvalidOperation
import os
from pathlib import Path
import re
import stat
import sys


NANOSECONDS_PER_SECOND = 1_000_000_000
MTIME = re.compile(r"[0-9]+(?:\.[0-9]{1,10})?\Z")


def parse_mtime_ns(value: str, manifest: Path, line_number: int) -> int:
    if not MTIME.fullmatch(value):
        raise ValueError(f"{manifest}:{line_number}: invalid mtime")
    try:
        nanoseconds = Decimal(value) * NANOSECONDS_PER_SECOND
    except InvalidOperation as error:
        raise ValueError(f"{manifest}:{line_number}: invalid mtime") from error
    if nanoseconds != nanoseconds.to_integral_value():
        raise ValueError(f"{manifest}:{line_number}: mtime exceeds nanosecond precision")
    return int(nanoseconds)


def parse_relative_path(value: str, manifest: Path, line_number: int) -> tuple[str, ...]:
    parts = tuple(value.split("/"))
    if not value or any(part in {"", ".", ".."} for part in parts):
        raise ValueError(f"{manifest}:{line_number}: invalid cache path")
    return parts


def read_latest_mtimes(manifests: list[Path]) -> dict[tuple[str, ...], int]:
    latest: dict[tuple[str, ...], int] = {}
    for manifest in manifests:
        if not manifest.is_file():
            raise ValueError(f"mtime manifest is missing: {manifest}")
        with manifest.open(encoding="utf-8") as source:
            for line_number, raw_line in enumerate(source, start=1):
                line = raw_line.rstrip("\n")
                if not line or line == "unchanged":
                    continue
                fields = line.split("\t")
                if len(fields) != 2:
                    raise ValueError(f"{manifest}:{line_number}: expected path and mtime")
                relative_path = parse_relative_path(fields[0], manifest, line_number)
                mtime_ns = parse_mtime_ns(fields[1], manifest, line_number)
                latest[relative_path] = max(latest.get(relative_path, -1), mtime_ns)
    return latest


def read_latest_trim_state(manifests: list[Path]) -> int | None:
    latest: int | None = None
    for manifest in manifests:
        if not manifest.is_file():
            raise ValueError(f"trim state is missing: {manifest}")
        value = manifest.read_text(encoding="ascii").strip()
        if not value or value == "unchanged":
            continue
        if not value.isdecimal():
            raise ValueError(f"trim state is invalid: {manifest}")
        timestamp = int(value)
        latest = timestamp if latest is None else max(latest, timestamp)
    return latest


def apply_mtimes(
    cache_dir: Path, mtime_manifests: list[Path], trim_state_manifests: list[Path]
) -> tuple[int, bool]:
    cache_root = cache_dir.resolve(strict=True)
    if not cache_root.is_dir():
        raise ValueError(f"Go build cache directory does not exist: {cache_dir}")

    latest = read_latest_mtimes(mtime_manifests)
    trim_state = read_latest_trim_state(trim_state_manifests)
    if trim_state is not None:
        trim_file = cache_root / "trim.txt"
        if trim_file.is_symlink():
            raise ValueError("trim state path is a symbolic link")
        if trim_file.exists():
            resolved_trim_file = trim_file.resolve(strict=True)
            if not resolved_trim_file.is_relative_to(cache_root):
                raise ValueError("trim state path escapes Go build cache")
            if not stat.S_ISREG(os.stat(resolved_trim_file).st_mode):
                raise ValueError("trim state path is not a regular file")
            trim_file = resolved_trim_file
        # Go reads the last trim time from this file's body, not its mtime.
        trim_file.write_text(str(trim_state), encoding="ascii")

    for relative_path, mtime_ns in latest.items():
        cache_file = cache_root.joinpath(*relative_path)
        if cache_file.is_symlink():
            raise ValueError(f"cache path is a symbolic link: {'/'.join(relative_path)}")
        resolved_file = cache_file.resolve(strict=True)
        if not resolved_file.is_relative_to(cache_root):
            raise ValueError(f"cache path escapes Go build cache: {'/'.join(relative_path)}")
        file_stat = os.stat(resolved_file, follow_symlinks=False)
        if not (stat.S_ISREG(file_stat.st_mode) or stat.S_ISDIR(file_stat.st_mode)):
            raise ValueError(f"cache path is not a file or directory: {'/'.join(relative_path)}")
        os.utime(
            resolved_file,
            ns=(file_stat.st_atime_ns, mtime_ns),
            follow_symlinks=False,
        )
    return len(latest), trim_state is not None


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("cache_dir", type=Path)
    parser.add_argument("--mtime-manifests", type=Path, nargs="+", required=True)
    parser.add_argument(
        "--trim-state-manifests", type=Path, nargs="+", required=True
    )
    args = parser.parse_args()
    try:
        count, restored_trim_state = apply_mtimes(
            args.cache_dir, args.mtime_manifests, args.trim_state_manifests
        )
    except (OSError, ValueError) as error:
        print(f"restore Go build cache mtimes: {error}", file=sys.stderr)
        return 1
    detail = "; restored Go trim state" if restored_trim_state else ""
    print(f"Restored modification times for {count} Go build cache entries{detail}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
