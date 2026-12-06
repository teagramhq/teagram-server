#!/usr/bin/env python3
"""Check tunnel token configuration or a running connector's /ready endpoint."""

from __future__ import annotations

import ipaddress
import sys
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.request import HTTPRedirectHandler, Request, build_opener


class NoRedirectHandler(HTTPRedirectHandler):
    def redirect_request(self, request, response, code, message, headers, new_url):
        return None


def tunnel_token_configured(path: str) -> bool:
    lines = Path(path).read_text(encoding="utf-8").splitlines()
    token_configured: bool | None = None

    for line in lines:
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        key, separator, value = line.partition("=")
        if not separator or key.strip() != "TUNNEL_TOKEN":
            continue
        if token_configured is not None:
            raise ValueError("duplicate TUNNEL_TOKEN assignments")
        value = value.strip()
        if len(value) >= 2 and value[0] == value[-1] and value[0] in "\"'":
            value = value[1:-1]
        token_configured = bool(value.strip())
    if token_configured is None:
        raise ValueError("TUNNEL_TOKEN assignment is missing")
    return token_configured


def tunnel_ready(address: str, port: int = 20241, timeout: float = 2.0) -> bool:
    try:
        host = ipaddress.IPv4Address(address)
        if not 1 <= port <= 65535:
            return False
        request = Request(
            f"http://{host.compressed}:{port}/ready",
            headers={"Connection": "close"},
        )
        opener = build_opener(NoRedirectHandler())
        with opener.open(request, timeout=timeout) as response:
            return response.status == 200
    except (HTTPError, OSError, URLError, ValueError):
        return False


def main(argv: list[str]) -> int:
    if len(argv) == 3 and argv[1] == "token-configured":
        try:
            return 0 if tunnel_token_configured(argv[2]) else 1
        except (OSError, UnicodeError):
            print("cloudflared token file cannot be read", file=sys.stderr)
            return 2
        except ValueError as error:
            print(f"invalid cloudflared token configuration: {error}", file=sys.stderr)
            return 2
    if len(argv) in (3, 4) and argv[1] == "ready":
        try:
            port = int(argv[3]) if len(argv) == 4 else 20241
        except ValueError:
            return 1
        return 0 if tunnel_ready(argv[2], port) else 1
    print(
        "usage: cloudflared-probe.py token-configured <env-file> | ready <ipv4> [port]",
        file=sys.stderr,
    )
    return 2


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
