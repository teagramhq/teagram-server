#!/usr/bin/env python3
"""Safely add the fixed fragment-link host to an existing demo env file."""

from __future__ import annotations

import os
import pathlib
import stat
import sys
import tempfile


VARIABLE = "TG_FRAGMENT_LINK_HOST"
VALUE = "demo.teagram.io"


def reject(message: str) -> None:
    print(f"demo env update rejected: {message}", file=sys.stderr)
    raise SystemExit(1)


def update(path: pathlib.Path) -> None:
    try:
        metadata = path.lstat()
    except OSError:
        reject("file-unavailable")
    if stat.S_ISLNK(metadata.st_mode) or not stat.S_ISREG(metadata.st_mode):
        reject("file-type")
    if metadata.st_uid != os.geteuid() or stat.S_IMODE(metadata.st_mode) != 0o600:
        reject("file-owner-or-mode")

    try:
        original_bytes = path.read_bytes()
        original = original_bytes.decode("utf-8")
    except (OSError, UnicodeDecodeError):
        reject("file-read")

    lines = original.splitlines(keepends=True)
    assignments = [
        line for line in lines if line.rstrip("\r\n").startswith(f"{VARIABLE}=")
    ]
    if len(assignments) > 1:
        reject("assignment-count")
    if assignments:
        current = assignments[0].rstrip("\r\n").partition("=")[2]
        if current != VALUE:
            reject("unexpected-fragment-link-host")
        return

    if "\r\n" in original:
        newline = "\r\n"
    elif "\n" in original:
        newline = "\n"
    elif "\r" in original:
        newline = "\r"
    else:
        newline = "\n"
    if lines and not lines[-1].endswith(("\n", "\r")):
        lines[-1] += newline
    lines.append(f"{VARIABLE}={VALUE}{newline}")
    updated = "".join(lines).encode("utf-8")

    descriptor = -1
    temporary: pathlib.Path | None = None
    try:
        descriptor, temporary_name = tempfile.mkstemp(
            prefix=f".{path.name}.", suffix=".tmp", dir=path.parent
        )
        temporary = pathlib.Path(temporary_name)
        os.fchown(descriptor, metadata.st_uid, metadata.st_gid)
        os.fchmod(descriptor, 0o600)
        with os.fdopen(descriptor, "wb") as output:
            descriptor = -1
            output.write(updated)
            output.flush()
            os.fsync(output.fileno())

        current_metadata = path.lstat()
        if (
            stat.S_ISLNK(current_metadata.st_mode)
            or not stat.S_ISREG(current_metadata.st_mode)
            or current_metadata.st_uid != metadata.st_uid
            or current_metadata.st_gid != metadata.st_gid
            or stat.S_IMODE(current_metadata.st_mode) != 0o600
            or current_metadata.st_dev != metadata.st_dev
            or current_metadata.st_ino != metadata.st_ino
            or path.read_bytes() != original_bytes
        ):
            reject("file-changed")

        os.replace(temporary, path)
        temporary = None
        directory_descriptor = os.open(path.parent, os.O_RDONLY | getattr(os, "O_DIRECTORY", 0))
        try:
            os.fsync(directory_descriptor)
        finally:
            os.close(directory_descriptor)
    except OSError:
        reject("atomic-write")
    finally:
        if descriptor >= 0:
            os.close(descriptor)
        if temporary is not None:
            temporary.unlink(missing_ok=True)


def main() -> None:
    if len(sys.argv) != 2:
        reject("usage")
    update(pathlib.Path(sys.argv[1]))
    print("demo env updated: TG_FRAGMENT_LINK_HOST")


if __name__ == "__main__":
    main()
