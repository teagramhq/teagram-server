#!/usr/bin/env python3
"""Record Docker OOM events after a sentinel event confirms subscription."""

from __future__ import annotations

import http.client
import json
import os
import re
import signal
import socket
import sys
from datetime import datetime, timezone
from urllib.parse import urlencode, urlsplit


class UnixHTTPConnection(http.client.HTTPConnection):
    def __init__(self, socket_path: str, timeout: int) -> None:
        super().__init__("localhost", timeout=timeout)
        self.socket_path = socket_path

    def connect(self) -> None:
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(self.timeout)
        self.sock.connect(self.socket_path)


class RecorderStopped(Exception):
    pass


def docker_connection(timeout_seconds: float) -> http.client.HTTPConnection:
    docker_host = os.environ.get("DOCKER_HOST", "unix:///var/run/docker.sock")
    if docker_host.startswith("unix://"):
        socket_path = docker_host.removeprefix("unix://")
        if not socket_path.startswith("/"):
            raise ValueError("DOCKER_HOST must name an absolute Unix socket")
        return UnixHTTPConnection(socket_path, timeout_seconds)
    if docker_host.startswith(("tcp://", "http://")):
        endpoint = (
            docker_host.removeprefix("tcp://")
            if docker_host.startswith("tcp://")
            else docker_host
        )
        parsed = urlsplit(endpoint if endpoint.startswith("http://") else f"http://{endpoint}")
        if parsed.hostname is None:
            raise ValueError("DOCKER_HOST must name a valid TCP endpoint")
        return http.client.HTTPConnection(
            parsed.hostname,
            parsed.port or 2375,
            timeout=timeout_seconds,
        )
    raise ValueError("Lima OOM event recorder requires a Unix or plain TCP Docker endpoint")


def event_cursor_seconds(since: str) -> str:
    started_at = datetime.strptime(since, "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=timezone.utc)
    return str(int(started_at.timestamp()))


def docker_api_request(
    method: str,
    target: str,
    timeout_seconds: float,
    payload: dict[str, object] | None = None,
) -> tuple[int, bytes]:
    connection = docker_connection(timeout_seconds)
    try:
        body = json.dumps(payload).encode("utf-8") if payload is not None else None
        headers = {"Content-Type": "application/json"} if body is not None else {}
        connection.request(method, target, body=body, headers=headers)
        response = connection.getresponse()
        return response.status, response.read()
    finally:
        connection.close()


def write_record(event_log: str, record: str) -> None:
    with open(event_log, "a", encoding="utf-8") as log:
        log.write(f"{record}\n")
        log.flush()
        os.fsync(log.fileno())


def stop_recorder(_signum: int, _frame: object) -> None:
    raise RecorderStopped


def create_probe_network(project_name: str, token: str, timeout_seconds: float) -> str:
    name = f"tdom-{token}"
    payload: dict[str, object] = {
        "Name": name,
        "Driver": "bridge",
        "Internal": True,
        "Labels": {
            "com.docker.compose.project": project_name,
            "com.teagram.demo.oom-monitor-token": token,
        },
    }
    status, body = docker_api_request(
        "POST",
        "/networks/create",
        timeout_seconds,
        payload,
    )
    if status != 201:
        detail = body.decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"Docker probe network create returned HTTP {status}: {detail}")
    response = json.loads(body)
    network_id = response.get("Id")
    if not isinstance(network_id, str) or not network_id:
        raise RuntimeError("Docker probe network response omitted its ID")
    return name


def remove_probe_network(name: str, timeout_seconds: float) -> None:
    status, body = docker_api_request("DELETE", f"/networks/{name}", timeout_seconds)
    if status not in (204, 404):
        detail = body.decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"Docker probe network removal returned HTTP {status}: {detail}")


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
    connection: http.client.HTTPConnection | None = None
    probe_network = f"tdom-{monitor_token}"
    probe_network_attempted = False
    cleanup_timeout_seconds = min(timeout_seconds, 2)
    exit_status = 0
    signal.signal(signal.SIGTERM, stop_recorder)
    signal.signal(signal.SIGINT, stop_recorder)
    try:
        cursor = event_cursor_seconds(since)
        filters = {"type": ["container", "network"]}
        target = f"/events?{urlencode({'since': cursor, 'filters': json.dumps(filters)})}"
        connection = docker_connection(timeout_seconds)
        connection.request("GET", target)
        response = connection.getresponse()
        if response.status != 200:
            detail = response.read(4096).decode("utf-8", errors="replace").strip()
            raise RuntimeError(f"Docker events returned HTTP {response.status}: {detail}")
        if connection.sock is None:
            raise RuntimeError("Docker event stream closed before subscription was confirmed")
        connection.sock.settimeout(timeout_seconds)
        probe_network_attempted = True
        create_probe_network(project_name, monitor_token, timeout_seconds)

        while True:
            line = response.readline()
            if not line:
                raise RuntimeError("Docker OOM event stream ended unexpectedly")
            event = json.loads(line)
            actor = event.get("Actor") or {}
            attributes = actor.get("Attributes") or {}
            event_type = event.get("Type")
            action = event.get("Action")
            if (
                event_type == "network"
                and action == "create"
                and attributes.get("name") == probe_network
            ):
                remove_probe_network(probe_network, timeout_seconds)
                probe_network_attempted = False
                connection.sock.settimeout(None)
                write_record(event_log, f"READY {since} {monitor_token}")
                continue
            if event_type != "container" or action != "oom":
                continue
            if attributes.get("com.docker.compose.project") != project_name:
                continue
            name = attributes.get("name") or actor.get("ID")
            if not isinstance(name, str) or not name or "\n" in name or "\r" in name:
                raise RuntimeError("Docker OOM event has no valid container identity")
            write_record(event_log, f"OOM {name}")
    except RecorderStopped:
        pass
    except (OSError, ValueError, RuntimeError, http.client.HTTPException) as error:
        print(f"Lima OOM event recorder: {error}", file=sys.stderr)
        exit_status = 1
    finally:
        if probe_network_attempted:
            try:
                remove_probe_network(probe_network, cleanup_timeout_seconds)
            except (OSError, ValueError, RuntimeError, http.client.HTTPException) as error:
                print(f"Lima OOM event recorder: probe network cleanup failed: {error}", file=sys.stderr)
                exit_status = 1
        if connection is not None:
            connection.close()
    return exit_status


if __name__ == "__main__":
    raise SystemExit(main())
