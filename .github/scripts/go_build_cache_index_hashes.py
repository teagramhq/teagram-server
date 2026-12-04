#!/usr/bin/env python3
"""Append content hashes for Go action-index files to a cache manifest."""

from __future__ import annotations

import argparse
import hashlib
from pathlib import Path


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as source:
        for chunk in iter(lambda: source.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def add_index_hashes(cache_dir: Path, source_manifest: Path, output_manifest: Path) -> None:
    with source_manifest.open(encoding="utf-8") as source, output_manifest.open(
        "w", encoding="utf-8"
    ) as output:
        for line_number, line in enumerate(source, start=1):
            fields = line.rstrip("\n").split("\t")
            if len(fields) != 3:
                raise ValueError(f"invalid cache manifest row {line_number}")
            relative_path, mtime, entry_type = fields
            content_hash = ""
            if entry_type == "f" and relative_path.endswith("-a"):
                content_hash = sha256_file(cache_dir / relative_path)
            output.write(
                f"{relative_path}\t{mtime}\t{entry_type}\t{content_hash}\n"
            )


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("cache_dir", type=Path)
    parser.add_argument("source_manifest", type=Path)
    parser.add_argument("output_manifest", type=Path)
    args = parser.parse_args()
    add_index_hashes(args.cache_dir, args.source_manifest, args.output_manifest)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
