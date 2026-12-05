#!/usr/bin/env python3
"""Render the persisted HAProxy slot selection for the demo stack."""

from __future__ import annotations

import os
import pathlib
import sys
import tempfile


def fail(message: str) -> None:
    print(f"teagram-demo HAProxy config: {message}", file=sys.stderr)
    raise SystemExit(1)


def remove_lima_egress_dependency(contents: str) -> str:
    lines = contents.splitlines(keepends=True)
    backend_starts = [
        index
        for index, line in enumerate(lines)
        if line.rstrip("\r\n") == "backend turnstile_egress"
    ]
    if len(backend_starts) != 1:
        fail("template egress backend is invalid")
    backend_start = backend_starts[0]
    backend_end = next(
        (
            index
            for index in range(backend_start + 1, len(lines))
            if lines[index].strip() and not lines[index][0].isspace()
        ),
        None,
    )
    if backend_end is None:
        fail("template egress backend is unterminated")
    del lines[backend_start:backend_end]

    health_dependency = "monitor fail if { nbsrv(turnstile_egress) eq 0 }"
    health_lines = [
        index for index, line in enumerate(lines) if line.strip() == health_dependency
    ]
    if len(health_lines) != 1:
        fail("template egress health dependency is invalid")
    del lines[health_lines[0]]

    rendered = "".join(lines)
    if "turnstile_egress" in rendered or "turnstile-egress" in rendered:
        fail("Lima configuration still references the egress backend")
    return rendered


def main() -> None:
    if len(sys.argv) not in {4, 5}:
        fail("usage: render-haproxy-config.py <active-service> <template> <destination> [target]")
    active, template_arg, destination_arg = sys.argv[1:4]
    target = sys.argv[4] if len(sys.argv) == 5 else "charlie"
    if active not in {"teagramd", "teagramd-next"}:
        fail("invalid active service")
    if target not in {"charlie", "lima"}:
        fail("invalid deployment target")

    template = pathlib.Path(template_arg)
    destination = pathlib.Path(destination_arg)
    try:
        contents = template.read_text(encoding="utf-8")
    except (OSError, UnicodeDecodeError):
        fail("template is unavailable")

    markers = {"@TEAGRAMD_DISABLED@", "@TEAGRAMD_NEXT_DISABLED@"}
    if any(contents.count(marker) != 2 for marker in markers):
        fail("template markers are invalid")
    contents = contents.replace(
        "@TEAGRAMD_DISABLED@", "" if active == "teagramd" else " disabled"
    )
    contents = contents.replace(
        "@TEAGRAMD_NEXT_DISABLED@", "" if active == "teagramd-next" else " disabled"
    )
    if target == "lima":
        contents = remove_lima_egress_dependency(contents)

    destination.parent.mkdir(mode=0o755, parents=True, exist_ok=True)
    if destination.parent.is_symlink() or not destination.parent.is_dir():
        fail("destination directory must be a real directory")
    if destination.is_symlink():
        fail("destination must not be a symlink")
    try:
        with tempfile.NamedTemporaryFile(
            mode="w",
            encoding="utf-8",
            dir=destination.parent,
            prefix=f".{destination.name}.",
            delete=False,
        ) as stream:
            temporary = pathlib.Path(stream.name)
            os.fchmod(stream.fileno(), 0o644)
            stream.write(contents)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temporary, destination)
        if os.geteuid() == 0:
            os.chown(destination, 0, 0)
    except OSError:
        try:
            temporary.unlink(missing_ok=True)
        except (UnboundLocalError, OSError):
            pass
        fail("could not write the active configuration")


if __name__ == "__main__":
    main()
