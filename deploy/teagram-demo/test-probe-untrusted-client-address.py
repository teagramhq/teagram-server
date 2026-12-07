#!/usr/bin/env python3
"""Verify the backend-peer address spoof probe sends one controlled request."""

from __future__ import annotations

import pathlib
import socket
import sys
import threading
import unittest
from unittest import mock


SCRIPT_DIR = pathlib.Path(__file__).resolve().parent
sys.path.insert(0, str(SCRIPT_DIR))
import probe_untrusted_client_address  # noqa: E402


class ProbeUntrustedClientAddressTests(unittest.TestCase):
    def test_sends_allowed_origin_upgrade_with_a_forged_forwarded_address(self) -> None:
        listener = socket.socket()
        listener.bind(("127.0.0.1", 0))
        listener.listen(1)
        received: list[bytes] = []

        def serve() -> None:
            connection, _ = listener.accept()
            with connection:
                received.append(connection.recv(4096))
                connection.sendall(
                    b"HTTP/1.1 101 Switching Protocols\r\n"
                    b"Connection: Upgrade\r\nUpgrade: websocket\r\n\r\n"
                )
            listener.close()

        thread = threading.Thread(target=serve)
        thread.start()
        try:
            with mock.patch.object(
                sys,
                "argv",
                ["probe-untrusted-client-address.py"],
            ):
                probe_untrusted_client_address.probe_untrusted_peer(
                    server="127.0.0.1", port=listener.getsockname()[1]
                )
        finally:
            thread.join(timeout=3)
            listener.close()

        self.assertFalse(thread.is_alive())
        request = received[0].decode("ascii")
        self.assertIn("GET /apiws HTTP/1.1\r\n", request)
        self.assertIn("Origin: https://web.teagram.io\r\n", request)
        self.assertIn(
            f"CF-Connecting-IP: {probe_untrusted_client_address.FORGED_ADDRESS}\r\n",
            request,
        )

    def test_fails_when_public_listener_does_not_upgrade(self) -> None:
        connection = mock.MagicMock()
        connection.__enter__.return_value = connection
        connection.makefile.return_value.readline.return_value = b"HTTP/1.1 403 Forbidden\r\n"
        with self.assertRaises(SystemExit):
            probe_untrusted_client_address.probe_untrusted_peer(
                connect=lambda _address, **_kwargs: connection,
                server="127.0.0.1",
                port=2446,
            )


if __name__ == "__main__":
    unittest.main()
