#!/usr/bin/env python3
"""Safely inspect or stop the Lima Docker OOM-event recorder."""

from __future__ import annotations

import argparse
import os
import select
import signal
import sys


TOKEN_ENV = b"TEAGRAM_DEMO_OOM_MONITOR_TOKEN="


def open_owned_pidfd(pid: int, token: str) -> int | None:
    if not hasattr(os, "pidfd_open") or not hasattr(signal, "pidfd_send_signal"):
        raise RuntimeError("Linux pidfd support is required to manage the OOM event monitor")

    try:
        pidfd = os.pidfd_open(pid, 0)
    except ProcessLookupError:
        return None

    try:
        if wait_for_exit(pidfd, 0):
            os.close(pidfd)
            return None
        try:
            with open(f"/proc/{pid}/environ", "rb") as process_environ:
                environ = process_environ.read().split(b"\0")
        except FileNotFoundError:
            os.close(pidfd)
            return None
        if TOKEN_ENV + token.encode() not in environ:
            raise PermissionError(f"PID {pid} is not the Lima OOM event recorder")
        return pidfd
    except Exception:
        os.close(pidfd)
        raise


def wait_for_exit(pidfd: int, timeout_seconds: float) -> bool:
    poller = select.poll()
    poller.register(pidfd, select.POLLIN | select.POLLHUP | select.POLLERR)
    return bool(poller.poll(max(0, int(timeout_seconds * 1000))))


def check(pid: int, token: str) -> int:
    try:
        pidfd = open_owned_pidfd(pid, token)
    except (OSError, RuntimeError) as error:
        print(f"OOM event monitor identity check failed: {error}", file=sys.stderr)
        return 1
    if pidfd is None:
        print("OOM event monitor is not running", file=sys.stderr)
        return 1
    os.close(pidfd)
    return 0


def stop(pid: int, token: str, timeout_seconds: float) -> int:
    try:
        pidfd = open_owned_pidfd(pid, token)
    except PermissionError as error:
        print(str(error), file=sys.stderr)
        return 3
    except (OSError, RuntimeError) as error:
        print(f"OOM event monitor could not be opened safely: {error}", file=sys.stderr)
        return 1
    if pidfd is None:
        return 0

    try:
        try:
            signal.pidfd_send_signal(pidfd, signal.SIGTERM)
        except ProcessLookupError:
            return 0
        if wait_for_exit(pidfd, timeout_seconds):
            return 0
        try:
            signal.pidfd_send_signal(pidfd, signal.SIGKILL)
        except ProcessLookupError:
            return 0
        if wait_for_exit(pidfd, 1):
            return 0
        print("OOM event monitor did not stop after SIGKILL", file=sys.stderr)
        return 1
    finally:
        os.close(pidfd)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("check", "stop"))
    parser.add_argument("pid", type=int)
    parser.add_argument("token")
    parser.add_argument("timeout", nargs="?", type=float, default=5)
    args = parser.parse_args()
    if args.pid <= 1:
        parser.error("pid must be greater than 1")
    if args.action == "check":
        return check(args.pid, args.token)
    return stop(args.pid, args.token, args.timeout)


if __name__ == "__main__":
    raise SystemExit(main())
