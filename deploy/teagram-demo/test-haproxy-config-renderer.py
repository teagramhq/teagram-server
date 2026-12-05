#!/usr/bin/env python3
"""Check target-specific HAProxy egress health configuration."""

from __future__ import annotations

import pathlib
import subprocess
import sys
import tempfile
import unittest


SCRIPT_DIR = pathlib.Path(__file__).resolve().parent
RENDERER = SCRIPT_DIR / "render-haproxy-config.py"
TEMPLATE = SCRIPT_DIR / "haproxy.cfg"


class RenderHaproxyConfigTests(unittest.TestCase):
    def test_lima_health_does_not_depend_on_the_egress_backend(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            for target, active in (
                ("charlie", "teagramd"),
                ("charlie", "teagramd-next"),
                ("lima", "teagramd"),
                ("lima", "teagramd-next"),
            ):
                with self.subTest(target=target, active=active):
                    destination = pathlib.Path(directory) / f"{target}-{active}.cfg"
                    subprocess.run(
                        [
                            sys.executable,
                            str(RENDERER),
                            active,
                            str(TEMPLATE),
                            str(destination),
                            target,
                        ],
                        check=True,
                    )
                    rendered = destination.read_text(encoding="utf-8")

                    self.assertIn("monitor fail if { nbsrv(teagramd) eq 0 }", rendered)
                    if target == "lima":
                        self.assertNotIn("turnstile_egress", rendered)
                        self.assertNotIn("turnstile-egress", rendered)
                    else:
                        self.assertIn("backend turnstile_egress", rendered)
                        self.assertIn(
                            "monitor fail if { nbsrv(turnstile_egress) eq 0 }",
                            rendered,
                        )

                    for slot in ("teagramd", "teagramd-next"):
                        server_line = next(
                            line.strip()
                            for line in rendered.splitlines()
                            if line.strip().startswith(f"server {slot} ")
                        )
                        self.assertEqual(
                            server_line.endswith(" disabled"), slot != active
                        )


if __name__ == "__main__":
    unittest.main()
