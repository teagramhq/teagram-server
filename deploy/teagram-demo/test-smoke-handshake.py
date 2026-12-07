#!/usr/bin/env python3
"""Exercise smoke WebSocket dialing and Host headers against a local stub."""

from __future__ import annotations

import base64
import hashlib
import http.client
import http.server
import io
import json
import pathlib
import sys
import tempfile
import threading
import unittest
from unittest import mock


SCRIPT_DIR = pathlib.Path(__file__).resolve().parent
sys.path.insert(0, str(SCRIPT_DIR))
import smoke  # noqa: E402


class HandshakeHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def do_GET(self) -> None:
        self.server.seen_hosts.append(self.headers.get("Host"))
        self.server.seen_client_addresses.append(self.headers.get("CF-Connecting-IP"))
        key = self.headers.get("Sec-WebSocket-Key", "")
        accept = base64.b64encode(
            hashlib.sha1((key + smoke.WS_GUID).encode("ascii")).digest()
        ).decode("ascii")
        self.send_response(101)
        self.send_header("Upgrade", "websocket")
        self.send_header("Connection", "Upgrade")
        self.send_header("Sec-WebSocket-Accept", accept)
        self.end_headers()

    def log_message(self, _format: str, *_args: object) -> None:
        pass


class SmokeHandshakeTests(unittest.TestCase):
    def setUp(self) -> None:
        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), HandshakeHandler)
        self.server.seen_hosts = []
        self.server.seen_client_addresses = []
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.targets: list[tuple[str, int]] = []
        self.real_http_connection = http.client.HTTPConnection
        self.real_https_connection = http.client.HTTPSConnection

        def local_connection(host: str, port: int, timeout: float = 5) -> object:
            self.targets.append((host, port))
            connection = self.real_http_connection("127.0.0.1", self.server.server_port, timeout=timeout)
            return connection

        self.local_connection = local_connection
        self.http_patch = mock.patch.object(smoke.http.client, "HTTPConnection", self.local_connection)
        self.https_patch = mock.patch.object(smoke.http.client, "HTTPSConnection", self.local_connection)
        self.http_patch.start()
        self.https_patch.start()

    def tearDown(self) -> None:
        self.http_patch.stop()
        self.https_patch.stop()
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=2)

    def test_tailnet_host_is_only_the_host_header(self) -> None:
        smoke.websocket_handshake(
            self.server.server_port,
            "https://teagram-dev.tailaa4918.ts.net",
            101,
            host="teagram-dev.tailaa4918.ts.net",
        )

        self.assertEqual(self.targets, [("127.0.0.1", self.server.server_port)])
        self.assertEqual(self.server.seen_hosts, ["teagram-dev.tailaa4918.ts.net"])

    def test_local_handshake_defaults_to_public_host_header(self) -> None:
        smoke.websocket_handshake(self.server.server_port, None, 101)

        self.assertEqual(self.targets, [("127.0.0.1", self.server.server_port)])
        self.assertEqual(self.server.seen_hosts, ["demo.teagram.io"])

    def test_client_address_probe_mode_sends_a_single_forwarded_address_handshake(self) -> None:
        with mock.patch.object(sys, "argv", ["smoke.py", "--client-address-probe"]):
            smoke.main()

        self.assertEqual(self.targets, [("127.0.0.1", 8080)])
        self.assertEqual(self.server.seen_hosts, ["demo.teagram.io"])
        self.assertEqual(self.server.seen_client_addresses, ["203.0.113.7"])

    def test_public_handshake_connects_to_public_host(self) -> None:
        smoke.websocket_handshake(443, "https://demo.teagram.io", 101, public=True)

        self.assertEqual(self.targets, [("demo.teagram.io", 443)])
        self.assertEqual(self.server.seen_hosts, ["demo.teagram.io"])

    def test_lima_smoke_probes_the_configured_origin_policy(self) -> None:
        calls: list[tuple[tuple[object, ...], dict[str, object]]] = []

        def capture(*args: object, **kwargs: object) -> None:
            calls.append((args, kwargs))

        with mock.patch.object(smoke, "websocket_handshake", side_effect=capture):
            smoke.check_lima_websocket_policy(8080, ["web.teagram.io"], True)

        def expected(port: int, origin: str | None, status: int, *, public: bool = False) -> bool:
            return any(
                args[0][0] == port
                and args[0][1] == origin
                and args[0][2] == status
                and args[1].get("public", False) == public
                for args in calls
            )

        self.assertTrue(expected(8080, "https://web.teagram.io", 101))
        self.assertTrue(expected(8080, "https://demo.teagram.io", 403))
        self.assertTrue(expected(8080, None, 403))
        self.assertTrue(expected(443, "https://web.teagram.io", 101, public=True))
        self.assertTrue(expected(443, "https://teagram-dev.tailaa4918.ts.net", 403, public=True))
        self.assertEqual(
            sum(args[0][2] == 400 for args in calls),
            3,
            "Lima smoke should retain missing, invalid, and duplicate CF header checks",
        )

    def test_lima_smoke_keeps_tailnet_origin_denied_when_allowlisted(self) -> None:
        calls: list[tuple[tuple[object, ...], dict[str, object]]] = []

        def capture(*args: object, **kwargs: object) -> None:
            calls.append((args, kwargs))

        with mock.patch.object(smoke, "websocket_handshake", side_effect=capture):
            smoke.check_lima_websocket_policy(
                8080,
                ["https://demo.teagram.io", "https://teagram-dev.tailaa4918.ts.net"],
                True,
            )

        def expected(port: int, origin: str, status: int, *, public: bool = False) -> bool:
            return any(
                args[0][0] == port
                and args[0][1] == origin
                and args[0][2] == status
                and args[1].get("public", False) == public
                for args in calls
            )

        self.assertTrue(expected(8080, "https://demo.teagram.io", 101))
        self.assertTrue(expected(443, "https://demo.teagram.io", 101, public=True))
        self.assertTrue(expected(8080, "https://teagram-dev.tailaa4918.ts.net", 403))
        self.assertTrue(
            expected(443, "https://teagram-dev.tailaa4918.ts.net", 403, public=True)
        )

    def test_lima_smoke_samples_a_full_origin_for_a_host_only_pattern(self) -> None:
        pattern = "web.teagram.io"
        origin = smoke.sample_origin(pattern)
        self.assertEqual(origin, "https://web.teagram.io")
        self.assertTrue(smoke.origin_pattern_matches(pattern, origin))

    def test_lima_smoke_parses_go_browser_only_boolean_spellings(self) -> None:
        with tempfile.TemporaryDirectory() as temporary_directory:
            path = pathlib.Path(temporary_directory) / "compose.json"
            environment = {
                "TG_CLIENT_ADDR_TRUST": "cf-connecting-ip",
                "TG_CLIENT_ADDR_CF_PROXY_CIDRS": "198.18.130.2/32",
                "TG_PUBLIC_WEBSOCKET_ALLOWED_ORIGINS": "web.teagram.io",
                "TG_PUBLIC_WEBSOCKET_BROWSER_ONLY": "TRUE",
                "TG_WEBSOCKET_BROWSER_ONLY": "TRUE",
            }
            for value in ("1", "t", "T", "TRUE", "true", "True"):
                with self.subTest(value=value):
                    environment["TG_PUBLIC_WEBSOCKET_BROWSER_ONLY"] = value
                    path.write_text(
                        json.dumps({"services": {"teagramd": {"environment": environment}}}),
                        encoding="utf-8",
                    )
                    self.assertTrue(smoke.read_lima_websocket_policy(path)[1])
            for value in ("0", "f", "F", "FALSE", "false", "False", ""):
                with self.subTest(value=value):
                    environment["TG_PUBLIC_WEBSOCKET_BROWSER_ONLY"] = value
                    path.write_text(
                        json.dumps({"services": {"teagramd": {"environment": environment}}}),
                        encoding="utf-8",
                    )
                    self.assertFalse(smoke.read_lima_websocket_policy(path)[1])

    def test_lima_smoke_samples_a_matching_origin_from_a_negated_character_class(self) -> None:
        pattern = "https://[^a]*.example"
        origin = smoke.sample_origin(pattern)
        calls: list[tuple[tuple[object, ...], dict[str, object]]] = []

        def capture(*args: object, **kwargs: object) -> None:
            calls.append((args, kwargs))

        with mock.patch.object(smoke, "websocket_handshake", side_effect=capture):
            smoke.check_lima_websocket_policy(8080, [pattern], True)

        def matching_probe(port: int, *, public: bool = False) -> bool:
            return any(
                args[0][0] == port
                and args[0][1] == origin
                and args[0][2] == 101
                and args[1].get("public", False) == public
                for args in calls
            )

        self.assertTrue(smoke.origin_pattern_matches(pattern, origin))
        self.assertTrue(matching_probe(8080))
        self.assertTrue(matching_probe(443, public=True))

    def test_lima_smoke_requires_a_matching_allowed_origin_probe(self) -> None:
        with (
            mock.patch.object(smoke, "websocket_handshake"),
            mock.patch.object(smoke, "origin_pattern_matches", return_value=False),
            mock.patch("sys.stderr", new_callable=io.StringIO),
            self.assertRaises(SystemExit),
        ):
            smoke.check_lima_websocket_policy(8080, ["https://web.teagram.io"], True)

    def test_lima_compose_policy_requires_the_cloudflare_trust_pair(self) -> None:
        with tempfile.TemporaryDirectory() as temporary_directory:
            path = pathlib.Path(temporary_directory) / "compose.json"
            environment = {
                "TG_CLIENT_ADDR_TRUST": "cf-connecting-ip",
                "TG_CLIENT_ADDR_CF_PROXY_CIDRS": "198.18.130.2/32",
                "TG_PUBLIC_WEBSOCKET_ALLOWED_ORIGINS": "web.teagram.io",
                "TG_PUBLIC_WEBSOCKET_BROWSER_ONLY": "true",
            }
            path.write_text(
                json.dumps({"services": {"teagramd": {"environment": environment}}}),
                encoding="utf-8",
            )
            self.assertEqual(
                smoke.read_lima_websocket_policy(path),
                (["web.teagram.io"], True),
            )
            environment["TG_CLIENT_ADDR_CF_PROXY_CIDRS"] = ""
            path.write_text(
                json.dumps({"services": {"teagramd": {"environment": environment}}}),
                encoding="utf-8",
            )
            with mock.patch("sys.stderr", new_callable=io.StringIO):
                with self.assertRaises(SystemExit):
                    smoke.read_lima_websocket_policy(path)


if __name__ == "__main__":
    unittest.main()
