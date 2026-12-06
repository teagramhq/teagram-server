#!/usr/bin/env python3
"""Send a forged public WebSocket address from an untrusted backend peer."""

from __future__ import annotations

import base64
import secrets
import socket
import sys
from collections.abc import Callable


FORGED_ADDRESS = "203.0.113.8"
BACKEND_SERVER = "198.18.130.253"
PUBLIC_WEBSOCKET_PORT = 2446


def probe_untrusted_peer(
    connect: Callable[..., socket.socket] | None = None,
    server: str = BACKEND_SERVER,
    port: int = PUBLIC_WEBSOCKET_PORT,
) -> None:
    if connect is None:
        connect = socket.create_connection
    key = base64.b64encode(secrets.token_bytes(16)).decode("ascii")
    request = (
        "GET /apiws HTTP/1.1\r\n"
        "Host: demo.teagram.io\r\n"
        "Origin: https://web.teagram.io\r\n"
        "Connection: Upgrade\r\n"
        "Upgrade: websocket\r\n"
        f"Sec-WebSocket-Key: {key}\r\n"
        "Sec-WebSocket-Version: 13\r\n"
        f"CF-Connecting-IP: {FORGED_ADDRESS}\r\n\r\n"
    ).encode("ascii")
    try:
        connection = connect((server, port), timeout=5)
        with connection:
            connection.sendall(request)
            status_line = connection.makefile("rb").readline(4096).decode(
                "ascii", errors="replace"
            )
    except OSError as error:
        raise SystemExit(f"untrusted backend peer probe failed: {type(error).__name__}") from error
    fields = status_line.split()
    if len(fields) < 2 or fields[0] != "HTTP/1.1" or fields[1] != "101":
        raise SystemExit("untrusted backend peer did not reach the public WebSocket listener")
    print(f"untrusted_client_address_probe=sent forged={FORGED_ADDRESS}")


if __name__ == "__main__":
    if len(sys.argv) != 1:
        raise SystemExit("probe-untrusted-client-address.py takes no arguments")
    probe_untrusted_peer()
