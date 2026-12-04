#!/usr/bin/env python3
"""Select and verify the shared Go build cache baseline for a merge job."""

from __future__ import annotations

import argparse
import sys


def select_worker_baseline(cache_keys: list[str]) -> tuple[str, str]:
    if not cache_keys:
        raise ValueError("worker cache keys are required")

    matched_keys = [key for key in cache_keys if key]
    if not matched_keys:
        return "empty", ""
    if len(matched_keys) != len(cache_keys) or len(set(matched_keys)) != 1:
        return "skip", ""
    return "matched", matched_keys[0]


def baseline_is_available(
    mode: str, expected_key: str, cache_hit: str, matched_key: str
) -> bool:
    if mode == "empty":
        return True
    return (
        mode == "matched"
        and bool(expected_key)
        and cache_hit == "true"
        and matched_key == expected_key
    )


def main() -> int:
    parser = argparse.ArgumentParser()
    commands = parser.add_subparsers(dest="command", required=True)
    select = commands.add_parser("select")
    select.add_argument("cache_keys", nargs="+")
    verify = commands.add_parser("verify")
    verify.add_argument("mode", choices=("empty", "matched", "skip"))
    verify.add_argument("expected_key")
    verify.add_argument("cache_hit")
    verify.add_argument("matched_key")
    args = parser.parse_args()

    if args.command == "select":
        mode, key = select_worker_baseline(args.cache_keys)
        print(f"mode={mode}")
        print(f"key={key}")
        return 0

    ready = baseline_is_available(
        args.mode, args.expected_key, args.cache_hit, args.matched_key
    )
    if not ready:
        if args.mode == "skip":
            reason = "worker cache restores did not share one baseline"
        else:
            reason = "worker Go cache baseline was unavailable to the merge job"
        print(f"::warning::{reason}; skip publishing this cache snapshot", file=sys.stderr)
    print(f"ready={'true' if ready else 'false'}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
