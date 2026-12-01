#!/usr/bin/env python3
"""Record Docker OOM events after the daemon confirms the event stream."""

from __future__ import annotations

import http.client
import json
import os
import re
import socket
import sys
from urllib.parse import urlencode


class UnixHTTPConnection(http.client.HTTPConnection):
    def __init__(self, socket_path: str, timeout: int) -> None:
        super().__init__("localhost", timeout=timeout)
        self.socket_path = socket_path

    def connect(self) -> None:
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(self.timeout)
        self.sock.connect(self.socket_path)


def event_endpoint() -> tuple[str, str]:
    docker_host = os.environ.get("DOCKER_HOST", "unix:///var/run/docker.sock")
    if not docker_host.startswith("unix://"):
        raise ValueError("Lima OOM event recorder requires a Unix Docker socket")
    socket_path = docker_host.removeprefix("unix://")
    if not socket_path.startswith("/"):
        raise ValueError("DOCKER_HOST must name an absolute Unix socket")
    return socket_path, "/events"


def write_record(event_log: str, record: str) -> None:
    with open(event_log, "a", encoding="utf-8") as log:
        log.write(f"{record}\n")
        log.flush()
        os.fsync(log.fileno())


def main() -> int:
    if len(sys.argv) != 5:
        print("usage: record-oom-events.py SINCE PROJECT EVENT_LOG TIMEOUT", file=sys.stderr)
        return 2
    since, project_name, event_log, timeout_value = sys.argv[1:]
    timeout_seconds = int(timeout_value)
    monitor_token = os.environ.get("TEAGRAM_DEMO_OOM_MONITOR_TOKEN", "")
    if not re.fullmatch(r"[0-9a-f-]{36}", monitor_token):
        print("Lima OOM event recorder: monitor identity is unavailable", file=sys.stderr)
        return 1
    connection: UnixHTTPConnection | None = None
    try:
        socket_path, endpoint = event_endpoint()
        filters = {
            "type": ["container"],
            "event": ["oom"],
            "label": [f"com.docker.compose.project={project_name}"],
        }
        target = f"{endpoint}?{urlencode({'since': since, 'filters': json.dumps(filters)})}"
        connection = UnixHTTPConnection(socket_path, timeout_seconds)
        connection.request("GET", target, headers={"Host": "localhost"})
        response = connection.getresponse()
        if response.status != 200:
            detail = response.read(4096).decode("utf-8", errors="replace").strip()
            raise RuntimeError(f"Docker events returned HTTP {response.status}: {detail}")
        if connection.sock is None:
            raise RuntimeError("Docker event stream closed before subscription was confirmed")
        connection.sock.settimeout(None)
        write_record(event_log, f"READY {since} {monitor_token}")

        while True:
            line = response.readline()
            if not line:
                raise RuntimeError("Docker OOM event stream ended unexpectedly")
            event = json.loads(line)
            if event.get("Action") != "oom":
                continue
            actor = event.get("Actor") or {}
            attributes = actor.get("Attributes") or {}
            name = attributes.get("name") or actor.get("ID")
            if not isinstance(name, str) or not name or "\n" in name or "\r" in name:
                raise RuntimeError("Docker OOM event has no valid container identity")
            write_record(event_log, f"OOM {name}")
    except (OSError, ValueError, RuntimeError, http.client.HTTPException) as error:
        print(f"Lima OOM event recorder: {error}", file=sys.stderr)
        return 1
    finally:
        if connection is not None:
            connection.close()


if __name__ == "__main__":
    raise SystemExit(main())
