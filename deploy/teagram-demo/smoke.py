#!/usr/bin/env python3
"""Check the demo app, discovery document, edge policy, and WebSocket origin."""

from __future__ import annotations

import argparse
import base64
import fnmatch
import hashlib
import http.client
import json
import pathlib
import re
import secrets
import sys
import urllib.error
import urllib.parse
import urllib.request


WS_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
TAILNET_WEBSOCKET_ENDPOINT = "wss://teagram-dev.tailaa4918.ts.net/apiws"
DEMO_CSP = (
    "default-src 'self'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'; "
    "frame-src 'self' https://challenges.cloudflare.com; object-src 'none'; "
    "script-src 'self' 'wasm-unsafe-eval' https://challenges.cloudflare.com; "
    "style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; "
    "media-src 'self' blob:; worker-src 'self' blob:; manifest-src 'self'; "
    "connect-src 'self' wss://demo.teagram.io https://challenges.cloudflare.com;"
)
TAILNET_CSP = DEMO_CSP.replace(
    "wss://demo.teagram.io",
    "wss://demo.teagram.io wss://teagram-dev.tailaa4918.ts.net",
)


def fail(message: str) -> None:
    print(f"demo smoke failed: {message}", file=sys.stderr)
    raise SystemExit(1)


def read_response(url: str, *, headers: dict[str, str] | None = None) -> tuple[int, object, bytes]:
    request = urllib.request.Request(url, headers=headers or {})
    try:
        response = urllib.request.urlopen(request, timeout=5)
    except urllib.error.HTTPError as error:
        return error.code, error.headers, error.read()
    except (OSError, urllib.error.URLError) as error:
        fail(f"request to {url} failed: {error}")
    with response:
        return response.status, response.headers, response.read()


def check_security_headers(headers: object, *, expected_csp: str = DEMO_CSP) -> None:
    csp = headers.get("Content-Security-Policy", "")
    if csp != expected_csp:
        fail("Content-Security-Policy differs from the approved demo web policy")
    for name, expected in (
        ("X-Content-Type-Options", "nosniff"),
        ("X-Frame-Options", "DENY"),
        ("Referrer-Policy", "no-referrer"),
    ):
        if headers.get(name) != expected:
            fail(f"{name} returned {headers.get(name)!r}, want {expected!r}")


def websocket_handshake(
    port: int,
    origin: str | None,
    expected_status: int,
    expected_policy: str | None = None,
    *,
    public: bool = False,
    host: str | None = None,
    cf_connecting_ip: str | None = "203.0.113.7",
    duplicate_cf_connecting_ip: str | None = None,
    x_forwarded_for: str | None = None,
) -> None:
    key = base64.b64encode(secrets.token_bytes(16)).decode("ascii")
    host = host or "demo.teagram.io"
    connection_type = http.client.HTTPSConnection if public else http.client.HTTPConnection
    connect_host = "demo.teagram.io" if public else "127.0.0.1"
    connection = connection_type(connect_host, 443 if public else port, timeout=5)
    source = f"to wss://demo.teagram.io/apiws from {origin}" if public else f"from {origin}"
    if origin is None:
        source = f"to wss://demo.teagram.io/apiws without Origin" if public else "without Origin"
    headers = {
        "Host": host,
        "Connection": "Upgrade",
        "Upgrade": "websocket",
        "Sec-WebSocket-Key": key,
        "Sec-WebSocket-Version": "13",
    }
    if not public and cf_connecting_ip is not None:
        headers["CF-Connecting-IP"] = cf_connecting_ip
    if not public and x_forwarded_for is not None:
        headers["X-Forwarded-For"] = x_forwarded_for
    if origin is not None:
        headers["Origin"] = origin
    try:
        connection.putrequest("GET", "/apiws", skip_host=True)
        for name, value in headers.items():
            connection.putheader(name, value)
        if not public and duplicate_cf_connecting_ip is not None:
            connection.putheader("CF-Connecting-IP", duplicate_cf_connecting_ip)
        connection.endheaders()
        response = connection.getresponse()
        if response.status != expected_status:
            fail(f"WebSocket handshake {source} returned HTTP {response.status}, want {expected_status}")
        if (
            expected_policy is not None
            and response.getheader("Teagram-Client-Policy") != expected_policy
        ):
            fail(f"WebSocket handshake {source} did not return Teagram-Client-Policy: {expected_policy}")
        if expected_status == 101:
            expected_accept = base64.b64encode(
                hashlib.sha1((key + WS_GUID).encode("ascii")).digest()
            ).decode("ascii")
            if response.getheader("Sec-WebSocket-Accept") != expected_accept:
                fail("WebSocket handshake accept value does not match the request key")
    except OSError as error:
        fail(f"WebSocket handshake {source} failed: {error}")
    finally:
        connection.close()


def origin_pattern_matches(pattern: str, origin: str) -> bool:
    parsed_origin = urllib.parse.urlsplit(origin)
    if not parsed_origin.netloc:
        return False
    target = parsed_origin.netloc
    if "://" in pattern:
        target = f"{parsed_origin.scheme}://{parsed_origin.netloc}"
    pattern_parts = pattern.split("/")
    target_parts = target.split("/")
    return len(pattern_parts) == len(target_parts) and all(
        fnmatch.fnmatchcase(target_part.lower(), pattern_part.lower().replace("[^", "[!"))
        for pattern_part, target_part in zip(pattern_parts, target_parts, strict=True)
    )


def sample_origin(pattern: str) -> str:
    parts = []
    index = 0
    while index < len(pattern):
        char = pattern[index]
        if char == "*":
            parts.append("smoke")
        elif char == "?":
            parts.append("x")
        elif char == "[":
            end = pattern.find("]", index + 1)
            if end == -1:
                fail("Lima WebSocket origin pattern has an invalid character class")
            character_class = pattern[index : end + 1].lower().replace("[^", "[!")
            if not pattern[index + 1 : end]:
                fail("Lima WebSocket origin pattern has an empty character class")
            sample = next(
                (
                    candidate
                    for candidate in "0123456789abcdefghijklmnopqrstuvwxyz-._"
                    if fnmatch.fnmatchcase(candidate, character_class)
                ),
                None,
            )
            if sample is None:
                fail("Lima WebSocket origin pattern has no simple character-class sample")
            parts.append(sample)
            index = end
        else:
            parts.append(char)
        index += 1
    sampled = "".join(parts)
    return sampled if "://" in pattern else f"https://{sampled}"


def read_lima_websocket_policy(path: pathlib.Path) -> tuple[list[str], bool]:
    try:
        config = json.loads(path.read_text(encoding="utf-8"))
        environment = config["services"]["teagramd"]["environment"]
    except (OSError, UnicodeDecodeError, json.JSONDecodeError, KeyError, TypeError) as error:
        fail(f"resolved Lima Compose config is invalid: {error}")
    if not isinstance(environment, dict):
        fail("resolved Lima Compose server environment is invalid")
    if (
        environment.get("TG_CLIENT_ADDR_TRUST") != "cf-connecting-ip"
        or environment.get("TG_CLIENT_ADDR_CF_PROXY_CIDRS") != "198.18.130.2/32"
    ):
        fail("resolved Lima Compose config has an invalid Cloudflare client trust pair")
    origins_value = environment.get("TG_PUBLIC_WEBSOCKET_ALLOWED_ORIGINS", "")
    browser_only_value = environment.get("TG_PUBLIC_WEBSOCKET_BROWSER_ONLY", "false")
    if not isinstance(origins_value, str) or not isinstance(browser_only_value, str):
        fail("resolved Lima Compose WebSocket policy has invalid value types")
    true_values = {"1", "t", "T", "TRUE", "true", "True"}
    false_values = {"", "0", "f", "F", "FALSE", "false", "False"}
    if browser_only_value not in true_values | false_values:
        fail("resolved Lima Compose public WebSocket browser-only setting is invalid")
    origins = [origin.strip() for origin in origins_value.split(",") if origin.strip()]
    return origins, browser_only_value in true_values


def check_lima_websocket_policy(port: int, origins: list[str], browser_only: bool) -> None:
    tailnet_origin = "https://teagram-dev.tailaa4918.ts.net"
    candidates = {sample_origin(pattern) for pattern in origins}
    candidates.update(
        {
            "https://demo.teagram.io",
            "https://web.teagram.io",
            "https://foreign.example",
            tailnet_origin,
        }
    )
    if not candidates:
        fail("resolved Lima Compose WebSocket origin policy has no probe candidates")
    matching_origins = {
        origin
        for origin in candidates
        if any(origin_pattern_matches(pattern, origin) for pattern in origins)
    }
    if not matching_origins:
        fail("resolved Lima Compose WebSocket origin policy has no matching probe candidate")
    allowed_origins = matching_origins - {tailnet_origin}
    if not allowed_origins:
        fail("resolved Lima Compose WebSocket origin policy has no matching public probe candidate")
    for origin in sorted(candidates):
        allowed = origin in allowed_origins
        websocket_handshake(port, origin, 101 if allowed else 403)
        websocket_handshake(443, origin, 101 if allowed else 403, public=True)

    no_origin_status = 403 if browser_only else 101
    no_origin_policy = "browser-only" if browser_only else None
    websocket_handshake(port, None, no_origin_status, no_origin_policy)
    websocket_handshake(443, None, no_origin_status, no_origin_policy, public=True)
    allowed_origin = sorted(allowed_origins)[0]
    websocket_handshake(port, allowed_origin, 400, cf_connecting_ip=None)
    websocket_handshake(port, allowed_origin, 400, cf_connecting_ip="not-an-ip")
    websocket_handshake(
        port,
        allowed_origin,
        400,
        cf_connecting_ip="192.0.2.44",
        duplicate_cf_connecting_ip="192.0.2.45",
    )


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bootstrap", action="store_true")
    parser.add_argument("--web-source-commit")
    parser.add_argument("--web-artifact-digest")
    parser.add_argument("--tailnet-port", type=int)
    parser.add_argument("--lima-compose-config", type=pathlib.Path)
    parser.add_argument("--client-address-probe", action="store_true")
    parser.add_argument("client_config", nargs="?")
    parser.add_argument("loopback_port", nargs="?", type=int, default=8080)
    args = parser.parse_args()
    if bool(args.web_source_commit) != bool(args.web_artifact_digest):
        fail("web source commit and artifact digest must be supplied together")
    if args.bootstrap and (args.web_source_commit or args.web_artifact_digest):
        fail("bootstrap mode cannot assert a web artifact identity")
    if args.web_source_commit and not re.fullmatch(r"[0-9a-f]{40}", args.web_source_commit):
        fail("web source commit must be a full 40-hex commit")
    if args.web_artifact_digest and not re.fullmatch(r"sha256:[0-9a-f]{64}", args.web_artifact_digest):
        fail("web artifact digest must be sha256")
    port = args.loopback_port
    if not 1 <= port <= 65535:
        fail("loopback-port must be between 1 and 65535")
    if args.tailnet_port is not None and not 1 <= args.tailnet_port <= 65535:
        fail("tailnet-port must be between 1 and 65535")
    if args.client_address_probe:
        if (
            args.bootstrap
            or args.web_source_commit
            or args.web_artifact_digest
            or args.tailnet_port is not None
            or args.lima_compose_config is not None
            or args.client_config is not None
        ):
            fail("client-address probe cannot be combined with full smoke options")
        websocket_handshake(port, "https://demo.teagram.io", 101)
        return
    if args.client_config is None:
        fail("client config is required outside client-address probe mode")

    base_url = f"http://127.0.0.1:{port}"
    try:
        expected = json.loads(pathlib.Path(args.client_config).read_text(encoding="utf-8"))
    except (OSError, UnicodeDecodeError, json.JSONDecodeError) as error:
        fail(f"client config is invalid: {error}")

    status, headers, body = read_response(base_url + "/")
    if status != 200:
        fail(f"root HTTP status is {status}")
    check_security_headers(headers)
    content_type = headers.get("Content-Type", "")
    if args.bootstrap:
        if content_type.split(";", 1)[0] != "text/plain" or body != b"Teagram demo server":
            fail("bootstrap root response does not match the demo status page")
    else:
        if content_type.split(";", 1)[0] != "text/html":
            fail(f"root Content-Type is {content_type!r}, want text/html")
        html = body.decode("utf-8", errors="replace")
        if "<title>Teagram Web</title>" not in html or "type=\"module\"" not in html:
            fail("root response does not contain the Teagram Web app shell")

        config_status, config_headers, config_body = read_response(base_url + "/teagram-config.json")
        if config_status != 200 or config_headers.get("Content-Type", "").split(";", 1)[0] != "application/json":
            fail("/teagram-config.json did not return application/json")
        if config_body != b'{"server":"demo.teagram.io","autoGuest":true}':
            fail("/teagram-config.json differs from the approved demo config")

        manifest_status, manifest_headers, manifest_body = read_response(base_url + "/mtproto-target.json")
        if manifest_status != 200 or manifest_headers.get("Content-Type", "").split(";", 1)[0] != "application/json":
            fail("/mtproto-target.json did not return application/json")
        try:
            manifest = json.loads(manifest_body)
        except json.JSONDecodeError as error:
            fail(f"/mtproto-target.json is invalid JSON: {error}")
        if (
            not isinstance(manifest, dict)
            or set(manifest) != {"mode", "endpoint", "fingerprint", "sourceCommit", "artifactDigest"}
            or manifest.get("mode") != "private"
            or not isinstance(manifest.get("endpoint"), str)
            or not manifest["endpoint"].startswith("wss://")
            or not re.fullmatch(r"[0-9a-f]{16}", str(manifest.get("fingerprint", "")))
            or not re.fullmatch(r"[0-9a-f]{40}", str(manifest.get("sourceCommit", "")))
            or not re.fullmatch(r"sha256:[0-9a-f]{64}", str(manifest.get("artifactDigest", "")))
        ):
            fail("/mtproto-target.json has an invalid private artifact identity")
        if args.web_source_commit and manifest.get("sourceCommit") != args.web_source_commit:
            fail("/mtproto-target.json source commit differs from the requested web release")
        if args.web_artifact_digest and manifest.get("artifactDigest") != args.web_artifact_digest:
            fail("/mtproto-target.json artifact digest differs from the requested web release")

        route_status, _, route_body = read_response(base_url + "/demo-smoke-route")
        if route_status != 200 or route_body != body:
            fail("SPA fallback did not serve index.html for a client route")

        asset_match = re.search(r"(?:src|href)=\"([^\"]+\.(?:m?js|css)(?:\?[^\"]*)?)\"", html)
        if asset_match is None:
            fail("root app shell does not reference a JavaScript or CSS asset")
        asset_url = urllib.parse.urljoin(base_url + "/", asset_match.group(1))
        if urllib.parse.urlparse(asset_url).netloc != f"127.0.0.1:{port}":
            fail("root app shell references an asset outside the demo origin")
        asset_status, asset_headers, _ = read_response(asset_url)
        asset_type = asset_headers.get("Content-Type", "")
        if asset_status != 200 or not ("javascript" in asset_type or "text/css" in asset_type):
            fail("the referenced app asset was not served with its static content type")

    request = urllib.request.Request(
        base_url + "/.well-known/teagramd/client",
        headers={"Origin": "https://web.teagram.io"},
    )
    try:
        with urllib.request.urlopen(request, timeout=5) as response:
            if response.status != 200:
                fail(f"discovery HTTP status is {response.status}")
            if response.headers.get("Access-Control-Allow-Origin") != "https://web.teagram.io":
                fail("discovery CORS origin does not match the web client")
            actual = json.loads(response.read())
    except (OSError, urllib.error.URLError, json.JSONDecodeError) as error:
        fail(f"discovery request failed: {error}")
    if actual != expected:
        fail("served discovery document differs from the generated client config")
    if actual.get("websocket", {}).get("endpoint") != "wss://demo.teagram.io/apiws":
        fail("discovery WebSocket endpoint is incorrect")

    health_headers = {"CF-Connecting-IP": "127.0.0.1"} if args.lima_compose_config else None
    health_status, _, _ = read_response(base_url + "/healthz", headers=health_headers)
    if health_status != 200:
        fail(f"upstream health HTTP status is {health_status}")

    admin_status, _, _ = read_response(base_url + "/admin/")
    if admin_status != 404:
        fail(f"/admin/ returned HTTP {admin_status}, want 404")

    if args.lima_compose_config:
        lima_origins, lima_browser_only = read_lima_websocket_policy(args.lima_compose_config)
        check_lima_websocket_policy(port, lima_origins, lima_browser_only)
    else:
        websocket_handshake(port, None, 403, "browser-only")
        websocket_handshake(port, "https://demo.teagram.io", 101)
        websocket_handshake(port, "https://web.teagram.io", 101)
        websocket_handshake(port, "https://foreign.example", 403)
        websocket_handshake(port, "https://teagram-dev.tailaa4918.ts.net", 403)
        websocket_handshake(port, "https://demo.teagram.io", 400, cf_connecting_ip=None, x_forwarded_for="192.0.2.44")
        websocket_handshake(port, "https://demo.teagram.io", 400, cf_connecting_ip="not-an-ip")
        websocket_handshake(
            port,
            "https://demo.teagram.io",
            400,
            cf_connecting_ip="192.0.2.44",
            duplicate_cf_connecting_ip="192.0.2.45",
        )
        websocket_handshake(443, None, 403, "browser-only", public=True)
        websocket_handshake(443, "https://demo.teagram.io", 101, public=True)
        websocket_handshake(443, "https://web.teagram.io", 101, public=True)
        websocket_handshake(443, "https://teagram-dev.tailaa4918.ts.net", 403, public=True)

    if args.tailnet_port is not None:
        tailnet_url = f"http://127.0.0.1:{args.tailnet_port}"
        tailnet_host = "teagram-dev.tailaa4918.ts.net"
        tailnet_status, tailnet_headers, tailnet_body = read_response(tailnet_url + "/")
        if tailnet_status != 200 or tailnet_body != body:
            fail("tailnet edge root response differs from the public edge")
        check_security_headers(tailnet_headers, expected_csp=TAILNET_CSP)
        tailnet_admin_status, _, _ = read_response(tailnet_url + "/admin/")
        if tailnet_admin_status != 404:
            fail(f"tailnet /admin/ returned HTTP {tailnet_admin_status}, want 404")
        bootstrap_status, bootstrap_headers, bootstrap_body = read_response(
            tailnet_url + "/teagram-config.json", headers={"Host": tailnet_host}
        )
        if bootstrap_status != 200 or bootstrap_headers.get("Content-Type", "").split(";", 1)[0] != "application/json":
            fail("tailnet /teagram-config.json did not return application/json")
        try:
            tailnet_bootstrap = json.loads(bootstrap_body)
        except json.JSONDecodeError as error:
            fail(f"tailnet Web bootstrap config is invalid: {error}")
        if tailnet_bootstrap != {"server": tailnet_host, "autoGuest": True}:
            fail("tailnet Web bootstrap config does not select the tailnet server")
        tailnet_discovery_status, _, tailnet_discovery_body = read_response(
            tailnet_url + "/.well-known/teagramd/client",
            headers={"Host": tailnet_bootstrap["server"]},
        )
        if tailnet_discovery_status != 200:
            fail(f"tailnet discovery HTTP status is {tailnet_discovery_status}")
        try:
            tailnet_discovery = json.loads(tailnet_discovery_body)
            expected_tailnet_discovery = json.loads(json.dumps(expected))
            expected_tailnet_discovery["websocket"]["endpoint"] = TAILNET_WEBSOCKET_ENDPOINT
        except (json.JSONDecodeError, KeyError, TypeError) as error:
            fail(f"tailnet discovery document is invalid: {error}")
        if tailnet_discovery != expected_tailnet_discovery:
            fail("tailnet discovery document differs from the dev-specific client config")
        if tailnet_discovery.get("websocket", {}).get("endpoint") != TAILNET_WEBSOCKET_ENDPOINT:
            fail("tailnet discovery WebSocket endpoint is incorrect")
        websocket_endpoint = urllib.parse.urlsplit(tailnet_discovery["websocket"]["endpoint"])
        if (
            websocket_endpoint.scheme != "wss"
            or websocket_endpoint.hostname != tailnet_bootstrap["server"]
            or websocket_endpoint.path != "/apiws"
        ):
            fail("tailnet Web bootstrap does not lead to the advertised /apiws endpoint")
        websocket_handshake(
            args.tailnet_port,
            f"https://{tailnet_bootstrap['server']}",
            101,
            host=websocket_endpoint.hostname,
            cf_connecting_ip="198.51.100.9",
            x_forwarded_for="203.0.113.8, 192.0.2.44",
        )
        websocket_handshake(
            args.tailnet_port,
            "https://foreign.example",
            403,
            host=tailnet_bootstrap["server"],
            cf_connecting_ip="198.51.100.9",
            x_forwarded_for="192.0.2.44",
        )
        websocket_handshake(
            args.tailnet_port,
            f"https://{tailnet_bootstrap['server']}",
            400,
            host=tailnet_bootstrap["server"],
            x_forwarded_for=None,
        )
        websocket_handshake(
            args.tailnet_port,
            f"https://{tailnet_bootstrap['server']}",
            400,
            host=tailnet_bootstrap["server"],
            x_forwarded_for="not-an-ip",
        )
    if args.lima_compose_config:
        print(
            "demo smoke=passed app=html config=valid discovery=cors health=200 "
            f"lima_websocket_policy=verified browser_only={str(lima_browser_only).lower()} "
            "missing_cf_ip=400 invalid_cf_ip=400 duplicate_cf_ip=400 admin=404"
        )
    else:
        print(
            "demo smoke=passed app=html config=valid discovery=cors health=200 "
            "local_websocket=101 public_websocket=101 no_origin=403 "
            "browser_only=present public_demo_origin=101 public_web_origin=101 "
            "foreign_origin=403 public_tailnet_origin=403 missing_cf_ip=400 "
            "invalid_cf_ip=400 duplicate_cf_ip=400 admin=404"
        )
    if args.tailnet_port is not None:
        print("tailnet_websocket=101 tailnet_foreign_origin=403 tailnet_missing_xff=400 tailnet_invalid_xff=400")


if __name__ == "__main__":
    main()
