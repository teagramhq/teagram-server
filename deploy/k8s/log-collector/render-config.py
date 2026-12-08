#!/usr/bin/env python3
"""Render the teagramd log collector ConfigMap from the reviewed config files.

The ConfigMap embeds the files verbatim as YAML block scalars, so the config
that is applied is byte-for-byte the config that the test and the reviewer read.
"""

import pathlib
import sys

SOURCE_DIR = pathlib.Path(__file__).resolve().parent
FILES = ("fluent-bit.conf", "parsers.conf")


def render() -> str:
    lines = [
        "apiVersion: v1",
        "kind: ConfigMap",
        "metadata:",
        "  name: teagram-log-collector-config",
        "  namespace: teagram-log-collector",
        "  labels:",
        "    app.kubernetes.io/name: teagram-log-collector",
        "data:",
    ]
    for name in FILES:
        text = (SOURCE_DIR / name).read_text(encoding="utf-8")
        if "\t" in text:
            raise SystemExit(f"{name} contains tabs; YAML block rendering needs spaces")
        lines.append(f"  {name}: |")
        for line in text.splitlines():
            lines.append(f"    {line}" if line else "")
    return "\n".join(lines) + "\n"


if __name__ == "__main__":
    sys.stdout.write(render())
