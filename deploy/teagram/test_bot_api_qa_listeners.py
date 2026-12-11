#!/usr/bin/env python3
import errno
import importlib.util
import io
import ipaddress
import os
import tempfile
import unittest
from contextlib import redirect_stderr
from pathlib import Path
from unittest.mock import patch


SCRIPT = Path(__file__).with_name("ops") / "bot_api_qa_listeners.py"
SPEC = importlib.util.spec_from_file_location("bot_api_qa_listeners", SCRIPT)
LISTENERS = importlib.util.module_from_spec(SPEC)
assert SPEC and SPEC.loader
SPEC.loader.exec_module(LISTENERS)


def encode_address(address: str) -> str:
    parsed = ipaddress.ip_address(address)
    packed = parsed.packed
    if parsed.version == 4:
        packed = packed[::-1]
    else:
        packed = b"".join(packed[index : index + 4][::-1] for index in range(0, 16, 4))
    return f"{packed.hex().upper()}:098F"


def tcp_row(address: str, inode: int) -> str:
    return f"0: {encode_address(address)} 00000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 {inode}"


class ListenerInspectionTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.proc = Path(self.temporary.name)
        (self.proc / "net").mkdir()
        self.write_tables([], [])

    def tearDown(self):
        self.temporary.cleanup()

    def write_tables(self, ipv4_rows, ipv6_rows):
        header = "sl local_address rem_address st tx_queue:rx_queue tr:tm->when retrnsmt uid timeout inode\n"
        (self.proc / "net" / "tcp").write_text(header + "".join(f"{row}\n" for row in ipv4_rows))
        (self.proc / "net" / "tcp6").write_text(header + "".join(f"{row}\n" for row in ipv6_rows))

    def add_process(self, pid: int, command: str, *inodes: int):
        process = self.proc / str(pid)
        (process / "fd").mkdir(parents=True)
        (process / "comm").write_bytes(command.encode("utf-8") + b"\n")
        self.write_state(pid, "S", command)
        for index, inode in enumerate(inodes):
            os.symlink(f"socket:[{inode}]", process / "fd" / str(index))

    def write_state(self, pid: int, state: str, command: str = "proc", threads: int = 1):
        process = self.proc / str(pid)
        process.mkdir(parents=True, exist_ok=True)
        # Fields 3 (state) and 20 (num_threads) are the ones the check reads; the rest is placeholder.
        fields = f"{state} 1 {pid} {pid} 0 -1 4194560 0 0 0 0 0 0 0 0 20 0 {threads} 0 0"
        (process / "stat").write_bytes(f"{pid} ({command}) {fields}\n".encode("utf-8"))

    def deny_fd_scan(self, pid: int):
        fd_path = self.proc / str(pid) / "fd"
        original_scandir = LISTENERS.os.scandir

        def scandir_denied(path, *args, **kwargs):
            if Path(path) == fd_path:
                raise PermissionError(errno.EACCES, "Permission denied", str(path))
            return original_scandir(path, *args, **kwargs)

        return patch.object(LISTENERS.os, "scandir", side_effect=scandir_denied, autospec=True)

    def deny_access(self, owner, method, denied_path):
        original = getattr(owner, method)

        def raise_eacces(path, *args, **kwargs):
            if Path(path) == denied_path:
                raise PermissionError(errno.EACCES, "Permission denied", str(path))
            return original(path, *args, **kwargs)

        return patch.object(owner, method, side_effect=raise_eacces, autospec=True)

    def inspect(self):
        return LISTENERS.inspect_listeners(self.proc, "100.64.1.1", "fd7a:115c:a1e0::1")

    def inspect_cli(self):
        stderr = io.StringIO()
        with redirect_stderr(stderr):
            status = LISTENERS.main(["100.64.1.1", "fd7a:115c:a1e0::1", str(self.proc)])
        return status, stderr.getvalue()

    def test_accepts_loopback_and_tailscale_listeners_owned_by_tailscaled(self):
        self.write_tables(
            [tcp_row("127.0.0.1", 1001), tcp_row("100.64.1.1", 1002)],
            [tcp_row("fd7a:115c:a1e0::1", 1003)],
        )
        self.add_process(50, "tailscaled", 1002, 1003)
        self.assertTrue(self.inspect())

    def test_ignores_processes_that_exit_during_owner_scan(self):
        self.write_tables([tcp_row("127.0.0.1", 1001), tcp_row("100.64.1.1", 1002)], [])
        self.add_process(50, "tailscaled", 1002)
        (self.proc / "49").mkdir()
        exited_process = self.proc / "51"
        (exited_process / "fd").mkdir(parents=True)
        os.symlink("socket:[1002]", exited_process / "fd" / "3")

        self.assertTrue(self.inspect())

    def test_ignores_esrch_for_exiting_pids_when_a_tailscaled_owner_survives(self):
        self.write_tables([tcp_row("127.0.0.1", 1001), tcp_row("100.64.1.1", 1002)], [])
        self.add_process(50, "tailscaled", 1002)
        self.add_process(51, "tailscaled", 1002)
        process = self.proc / "51"
        failures = (
            ("fd scan", LISTENERS.os, "scandir", process / "fd"),
            ("fd readlink", LISTENERS.os, "readlink", process / "fd" / "0"),
            ("comm read", Path, "read_bytes", process / "comm"),
        )

        for stage, owner, method, failed_path in failures:
            original = getattr(owner, method)

            def raise_esrch(path, *args, target=failed_path, delegate=original, **kwargs):
                if Path(path) == target:
                    raise ProcessLookupError(errno.ESRCH, "process exited", str(path))
                return delegate(path, *args, **kwargs)

            with self.subTest(stage=stage):
                with patch.object(owner, method, side_effect=raise_esrch, autospec=True):
                    self.assertTrue(self.inspect())

    def test_ignores_esrch_during_fd_scandir_iteration(self):
        self.write_tables([tcp_row("127.0.0.1", 1001), tcp_row("100.64.1.1", 1002)], [])
        self.add_process(50, "tailscaled", 1002)
        self.add_process(51, "tailscaled", 1002)
        fd_path = self.proc / "51" / "fd"
        original_scandir = LISTENERS.os.scandir

        class InterruptedScandir:
            def __init__(self, entries, path):
                self.entries = iter(entries)
                self.path = path
                self.yielded = False

            def __enter__(self):
                return self

            def __exit__(self, _exc_type, _exc_value, _traceback):
                return False

            def __iter__(self):
                return self

            def __next__(self):
                if self.yielded:
                    raise ProcessLookupError(errno.ESRCH, "process exited", str(self.path))
                self.yielded = True
                return next(self.entries)

        def scandir_with_exit(path):
            if Path(path) == fd_path:
                with original_scandir(path) as entries:
                    return InterruptedScandir(list(entries), path)
            return original_scandir(path)

        with patch.object(LISTENERS.os, "scandir", side_effect=scandir_with_exit, autospec=True):
            self.assertTrue(self.inspect())

    def test_skips_unreadable_fd_of_exiting_pid(self):
        self.write_tables([tcp_row("127.0.0.1", 1001), tcp_row("100.64.1.1", 1002)], [])
        self.add_process(50, "tailscaled", 1002)
        for pid, state in ((51, "Z"), (52, "X")):
            with self.subTest(state=state):
                self.add_process(pid, "tailscaled", 1002)
                self.write_state(pid, state)
                with self.deny_fd_scan(pid):
                    self.assertTrue(self.inspect())

    def test_skips_unreadable_descriptor_and_comm_of_exiting_pid(self):
        self.write_tables([tcp_row("127.0.0.1", 1001), tcp_row("100.64.1.1", 1002)], [])
        self.add_process(50, "tailscaled", 1002)
        self.add_process(51, "tailscaled", 1002)
        self.write_state(51, "Z")
        process = self.proc / "51"
        for stage, owner, method, denied_path in (
            ("fd readlink", LISTENERS.os, "readlink", process / "fd" / "0"),
            ("comm read", Path, "read_bytes", process / "comm"),
        ):
            with self.subTest(stage=stage):
                with self.deny_access(owner, method, denied_path):
                    self.assertTrue(self.inspect())

    def test_fails_on_unreadable_descriptor_or_comm_of_live_pid_naming_the_pid(self):
        self.write_tables([tcp_row("127.0.0.1", 1001), tcp_row("100.64.1.1", 1002)], [])
        self.add_process(50, "tailscaled", 1002)
        self.add_process(51, "tailscaled", 1002)
        process = self.proc / "51"
        for stage, owner, method, denied_path in (
            ("fd readlink", LISTENERS.os, "readlink", process / "fd" / "0"),
            ("comm read", Path, "read_bytes", process / "comm"),
        ):
            with self.subTest(stage=stage):
                with self.deny_access(owner, method, denied_path):
                    status, stderr = self.inspect_cli()

                self.assertEqual(1, status)
                self.assertIn("cannot inspect live process 51", stderr)
                self.assertIn("Permission denied", stderr)
                self.assertNotIn("Traceback", stderr)

    def test_fails_on_unreadable_fd_of_live_pid_naming_the_pid(self):
        self.write_tables([tcp_row("127.0.0.1", 1001), tcp_row("100.64.1.1", 1002)], [])
        self.add_process(50, "tailscaled", 1002)
        self.add_process(51, "tailscaled", 1002)
        with self.deny_fd_scan(51):
            status, stderr = self.inspect_cli()

        self.assertEqual(1, status)
        self.assertIn("cannot inspect live process 51", stderr)
        self.assertIn("Permission denied", stderr)
        self.assertNotIn("Traceback", stderr)

    def test_skips_unreadable_fd_of_zombie_with_non_ascii_name(self):
        self.write_tables([tcp_row("127.0.0.1", 1001), tcp_row("100.64.1.1", 1002)], [])
        self.add_process(50, "tailscaled", 1002)
        self.add_process(51, "prögram-ü", 1002)
        self.write_state(51, "Z", "prögram-ü", threads=1)
        with self.deny_fd_scan(51):
            self.assertTrue(self.inspect())

    def test_fails_on_unreadable_fd_of_live_pid_with_non_ascii_name_naming_the_pid(self):
        self.write_tables([tcp_row("127.0.0.1", 1001), tcp_row("100.64.1.1", 1002)], [])
        self.add_process(50, "tailscaled", 1002)
        self.add_process(51, "prögram-ü", 1002)
        with self.deny_fd_scan(51):
            status, stderr = self.inspect_cli()

        self.assertEqual(1, status)
        self.assertIn("cannot inspect live process 51", stderr)
        self.assertIn("Permission denied", stderr)
        self.assertNotIn("Traceback", stderr)

    def test_fails_on_unreadable_fd_of_zombie_leader_with_surviving_thread(self):
        self.write_tables([tcp_row("127.0.0.1", 1001), tcp_row("100.64.1.1", 1002)], [])
        self.add_process(50, "tailscaled", 1002)
        self.add_process(51, "tailscaled", 1002)
        self.write_state(51, "Z", "tailscaled", threads=2)
        (self.proc / "51" / "task" / "52").mkdir(parents=True)
        with self.deny_fd_scan(51):
            status, stderr = self.inspect_cli()

        self.assertEqual(1, status)
        self.assertIn("cannot inspect exiting process 51 while its threads remain", stderr)
        self.assertIn("Permission denied", stderr)
        self.assertNotIn("Traceback", stderr)

    def test_fails_on_unreadable_stat_of_unreaped_pid_naming_the_pid_and_cause(self):
        self.write_tables([tcp_row("127.0.0.1", 1001), tcp_row("100.64.1.1", 1002)], [])
        self.add_process(50, "tailscaled", 1002)
        self.add_process(51, "tailscaled", 1002)
        self.write_state(51, "Z", "tailscaled")
        stat_path = self.proc / "51" / "stat"
        original_read_bytes = Path.read_bytes

        def read_bytes_with_io_error(path, *args, **kwargs):
            if Path(path) == stat_path:
                raise OSError(errno.EIO, "Input/output error", str(path))
            return original_read_bytes(path, *args, **kwargs)

        with self.deny_fd_scan(51), patch.object(
            Path, "read_bytes", side_effect=read_bytes_with_io_error, autospec=True
        ):
            status, stderr = self.inspect_cli()

        self.assertEqual(1, status)
        self.assertIn("cannot inspect process 51", stderr)
        self.assertIn("Input/output error", stderr)
        self.assertNotIn("Traceback", stderr)

    def test_fails_on_zombie_leader_stat_without_thread_count_naming_the_pid(self):
        self.write_tables([tcp_row("127.0.0.1", 1001), tcp_row("100.64.1.1", 1002)], [])
        self.add_process(50, "tailscaled", 1002)
        self.add_process(51, "tailscaled", 1002)
        (self.proc / "51" / "stat").write_bytes(b"51 (tailscaled) Z 1 51 51\n")
        with self.deny_fd_scan(51):
            status, stderr = self.inspect_cli()

        self.assertEqual(1, status)
        self.assertIn("cannot inspect exiting process 51: thread count unreadable", stderr)
        self.assertIn("Permission denied", stderr)
        self.assertNotIn("Traceback", stderr)

    def test_fails_on_zombie_leader_when_a_replacement_status_reports_one_thread(self):
        self.write_tables([tcp_row("127.0.0.1", 1001), tcp_row("100.64.1.1", 1002)], [])
        self.add_process(50, "tailscaled", 1002)
        self.add_process(51, "tailscaled", 1002)
        self.write_state(51, "Z", "tailscaled", threads=2)
        # A live leader that took over the pid after the zombie's stat read would report one thread here.
        (self.proc / "51" / "status").write_text("Name:\ttailscaled\nState:\tS\nThreads:\t1\n", encoding="utf-8")
        with self.deny_fd_scan(51):
            status, stderr = self.inspect_cli()

        self.assertEqual(1, status)
        self.assertIn("cannot inspect exiting process 51 while its threads remain", stderr)
        self.assertNotIn("Traceback", stderr)

    def test_reports_fd_directory_errors_with_path_and_cause(self):
        self.write_tables([tcp_row("100.64.1.1", 1002)], [])
        fd_path = self.proc / "50" / "fd"
        fd_path.parent.mkdir()
        self.write_state(50, "S")
        fd_path.write_text("not a directory")

        status, stderr = self.inspect_cli()

        self.assertEqual(1, status)
        self.assertIn(str(fd_path), stderr)
        self.assertIn("[Errno", stderr)

    def test_reports_fd_readlink_errors_with_path_and_cause(self):
        self.write_tables([tcp_row("100.64.1.1", 1002)], [])
        fd_path = self.proc / "50" / "fd"
        fd_path.mkdir(parents=True)
        self.write_state(50, "S")
        descriptor_path = fd_path / "3"
        descriptor_path.write_text("not a symlink")

        status, stderr = self.inspect_cli()

        self.assertEqual(1, status)
        self.assertIn(str(descriptor_path), stderr)
        self.assertIn("[Errno", stderr)

    def test_reports_process_name_errors_with_path_and_cause(self):
        self.write_tables([tcp_row("100.64.1.1", 1002)], [])
        process = self.proc / "50"
        (process / "fd").mkdir(parents=True)
        self.write_state(50, "S")
        os.symlink("socket:[1002]", process / "fd" / "3")
        comm_path = process / "comm"
        comm_path.mkdir()

        status, stderr = self.inspect_cli()

        self.assertEqual(1, status)
        self.assertIn(str(comm_path), stderr)
        self.assertIn("[Errno", stderr)

    def test_accepts_no_listener(self):
        self.assertFalse(self.inspect())

    def test_rejects_wildcard_lan_and_public_listeners(self):
        for address in ("0.0.0.0", "192.168.1.20", "203.0.113.8"):
            with self.subTest(address=address):
                self.write_tables([tcp_row(address, 1001)], [])
                with self.assertRaisesRegex(ValueError, "unexpected listener address"):
                    self.inspect()

    def test_rejects_tailscale_address_owned_by_another_process(self):
        self.write_tables([tcp_row("100.64.1.1", 1002)], [])
        self.add_process(50, "not-tailscaled", 1002)
        with self.assertRaisesRegex(ValueError, "not owned by tailscaled"):
            self.inspect()

    def test_rejects_tailscale_address_with_no_resolvable_process(self):
        self.write_tables([tcp_row("100.64.1.1", 1002)], [])
        with self.assertRaisesRegex(ValueError, "not owned by tailscaled"):
            self.inspect()

    def test_rejects_tailnet_address_outside_expected_interface(self):
        self.write_tables([tcp_row("100.64.1.2", 1002)], [])
        with self.assertRaisesRegex(ValueError, "unexpected listener address"):
            self.inspect()


if __name__ == "__main__":
    unittest.main()
