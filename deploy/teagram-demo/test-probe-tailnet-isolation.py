#!/usr/bin/env python3
"""Tests for the lima and teagram-dev private-network isolation probes."""

from __future__ import annotations

import pathlib
import socket
import struct
import subprocess
import sys
import unittest
from unittest import mock


SCRIPT_DIR = pathlib.Path(__file__).resolve().parent
sys.path.insert(0, str(SCRIPT_DIR))
import probe_tailnet_isolation  # noqa: E402


DEMO_GATEWAY_TARGETS = (
    ("lima-demo-backend-gateway", "198.18.130.128", 22),
    ("lima-demo-egress-gateway", "198.18.132.1", 22),
    ("lima-demo-edge-gateway", "198.18.133.1", 22),
)


class ProbeTailnetIsolationTests(unittest.TestCase):
    def test_lima_tailnet_target_is_the_live_charlie_peer(self) -> None:
        self.assertEqual(
            probe_tailnet_isolation.TAILNET_PEER,
            ("tailnet", "100.80.148.123", 22),
        )

    def test_demo_bridge_gateway_networks_are_discovered(self) -> None:
        self.assertEqual(
            probe_tailnet_isolation.LIMA_DEMO_GATEWAY_NETWORKS,
            (
                ("lima-demo-backend-gateway", "teagram-demo_backend"),
                ("lima-demo-egress-gateway", "teagram-demo_egress"),
                ("lima-demo-edge-gateway", "teagram-demo_edge"),
            ),
        )
        ipam_configurations = (
            '[{"Subnet":"198.18.130.0/24","Gateway":"198.18.130.128"}]',
            '[{"Subnet":"198.18.132.0/24","Gateway":"198.18.132.1"}]',
            '[{"Subnet":"198.18.133.0/24","Gateway":"198.18.133.1"}]',
        )
        with mock.patch.object(
            probe_tailnet_isolation,
            "_one_line_command",
            side_effect=ipam_configurations,
        ) as command:
            self.assertEqual(
                probe_tailnet_isolation.lima_demo_gateway_targets(), DEMO_GATEWAY_TARGETS
            )
        self.assertEqual(
            [call.args[0][-1] for call in command.call_args_list],
            [network for _, network in probe_tailnet_isolation.LIMA_DEMO_GATEWAY_NETWORKS],
        )

    def test_lima_probe_targets_each_blocked_destination_class(self) -> None:
        self.assertEqual(
            probe_tailnet_isolation.LIMA_BLOCKED_TARGETS,
            (
                ("rfc1918-10", "10.0.0.1", 22),
                ("rfc1918-172", "172.16.0.1", 22),
                ("rfc1918-192", "192.168.0.1", 22),
                ("cgnat", "100.64.0.1", 22),
                ("link-local-metadata", "169.254.169.254", 80),
            ),
        )

    def test_lima_targets_tailnet_peer_and_discovered_lan_gateway(self) -> None:
        host_targets = (
            ("lima-host-eth0", "10.0.0.2", 22),
            ("lima-host-tailscale0", "100.100.0.3", 22),
        )
        with (
            mock.patch.object(
                probe_tailnet_isolation.socket,
                "create_connection",
                side_effect=TimeoutError,
            ) as connect,
            mock.patch.object(
                probe_tailnet_isolation,
                "dns_query_a",
                side_effect=("93.184.216.34", "104.16.132.229"),
            ) as dns,
            mock.patch.object(probe_tailnet_isolation, "public_https_request") as https,
            mock.patch.object(probe_tailnet_isolation, "siteverify_request") as siteverify,
            mock.patch.object(probe_tailnet_isolation, "probe_multicast_target") as multicast,
        ):
            probe_tailnet_isolation.probe_lima_inside_network(
                "10.0.0.1", host_targets, demo_gateway_targets=DEMO_GATEWAY_TARGETS
            )

        self.assertEqual(
            [call.args[0] for call in connect.call_args_list],
            [
                ("100.80.148.123", 22),
                *[
                    (address, port)
                    for _, address, port in probe_tailnet_isolation.LIMA_BLOCKED_TARGETS
                ],
                ("10.0.0.1", 22),
                *((address, port) for _, address, port in DEMO_GATEWAY_TARGETS),
                ("10.0.0.2", 22),
                ("100.100.0.3", 22),
            ],
        )
        dns.assert_has_calls(
            [
                mock.call("example.com"),
                mock.call("challenges.cloudflare.com"),
            ]
        )
        https.assert_called_once_with("example.com", "93.184.216.34")
        siteverify.assert_called_once_with("104.16.132.229")
        multicast.assert_not_called()

    def test_lima_probe_enters_the_running_teagramd_network_namespace(self) -> None:
        with (
            mock.patch.object(probe_tailnet_isolation.os, "geteuid", return_value=0),
            mock.patch.object(
                probe_tailnet_isolation, "lima_lan_gateway", return_value="10.0.0.1"
            ),
            mock.patch.object(
                probe_tailnet_isolation,
                "require_host_control_target",
            ) as host_control,
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_host_address_targets",
                return_value=(("lima-host-eth0", "10.0.0.2", 22),),
            ),
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_demo_ipv6_enabled",
                return_value=False,
            ),
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_demo_gateway_targets",
                return_value=DEMO_GATEWAY_TARGETS,
            ),
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_probe_container_identity",
                return_value=(4321, "198.18.132.8"),
            ),
            mock.patch.object(
                probe_tailnet_isolation.subprocess,
                "run",
                return_value=mock.Mock(returncode=0),
            ) as run,
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_firewall_lock_acquire",
                side_effect=(42, 43),
            ) as acquire_lock,
            mock.patch.object(
                probe_tailnet_isolation, "lima_firewall_lock_release"
            ) as release_lock,
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_multicast_drop_rule_position",
                return_value=3,
            ),
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_link_local_drop_rule_position",
                return_value=6,
            ),
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_link_local_probe_packet_count",
                side_effect=(0, 2),
            ) as link_local_counter,
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_egress_multicast_drop_rule_position",
                return_value=11,
            ) as egress_multicast_drop,
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_multicast_probe_packet_count",
                side_effect=(0, 1),
            ) as probe_counter,
            mock.patch.object(
                probe_tailnet_isolation,
                "_one_line_command",
            ) as iptables_command,
            mock.patch("builtins.print") as success_marker,
        ):
            probe_tailnet_isolation.run_lima_probe_from_host()

        self.assertEqual(run.call_count, 3)
        inside_command, metadata_command, multicast_command = [
            call.args[0] for call in run.call_args_list
        ]
        self.assertEqual(inside_command[:5], ["nsenter", "--target", "4321", "--net", "--"])
        self.assertEqual(inside_command[-1], "--inside")
        self.assertEqual(metadata_command[:5], ["nsenter", "--target", "4321", "--net", "--"])
        self.assertEqual(metadata_command[-1], "--metadata-only")
        self.assertEqual(
            run.call_args_list[0].kwargs["env"]["TEAGRAM_DEMO_LAN_GATEWAY"], "10.0.0.1"
        )
        self.assertEqual(
            run.call_args_list[0].kwargs["env"]["TEAGRAM_DEMO_HOST_ADDRESSES"], "10.0.0.2"
        )
        self.assertEqual(
            run.call_args_list[0].kwargs["env"]["TEAGRAM_DEMO_IPV6_ENABLED"], "false"
        )
        self.assertEqual(
            run.call_args_list[0].kwargs["env"]["TEAGRAM_DEMO_SKIP_METADATA_PROBE"],
            "true",
        )
        self.assertEqual(
            run.call_args_list[0].kwargs["env"]["TEAGRAM_DEMO_GATEWAY_ADDRESSES"],
            "198.18.130.128 198.18.132.1 198.18.133.1",
        )
        self.assertEqual(multicast_command[:5], ["nsenter", "--target", "4321", "--net", "--"])
        self.assertEqual(multicast_command[-1], "--multicast-only")
        metadata_source_port = int(
            run.call_args_list[1].kwargs["env"]["TEAGRAM_DEMO_METADATA_PROBE_SOURCE_PORT"]
        )
        self.assertGreaterEqual(metadata_source_port, 32768)
        self.assertLessEqual(metadata_source_port, 65535)
        self.assertEqual(
            run.call_args_list[1].kwargs["env"]["TEAGRAM_DEMO_METADATA_PROBE_SOURCE_IP"],
            "198.18.132.8",
        )
        multicast_port = int(
            run.call_args_list[2].kwargs["env"]["TEAGRAM_DEMO_MULTICAST_PROBE_PORT"]
        )
        self.assertGreaterEqual(multicast_port, 32768)
        self.assertLessEqual(multicast_port, 65535)
        self.assertEqual(acquire_lock.call_count, 2)
        release_lock.assert_has_calls([mock.call(42), mock.call(43)])
        link_local_counter.assert_has_calls(
            [
                mock.call("198.18.132.8", metadata_source_port, mock.ANY),
                mock.call("198.18.132.8", metadata_source_port, mock.ANY),
            ]
        )
        egress_multicast_drop.assert_called_once_with()
        probe_counter.assert_has_calls(
            [
                mock.call("198.18.132.8", multicast_port, mock.ANY),
                mock.call("198.18.132.8", multicast_port, mock.ANY),
            ]
        )
        metadata_add, metadata_remove, multicast_add, multicast_remove = [
            call.args[0] for call in iptables_command.call_args_list
        ]
        self.assertEqual(metadata_add[5:8], ["-I", "TEAGRAM_DEMO_EGRESS", "6"])
        self.assertIn("198.18.132.8/32", metadata_add)
        self.assertIn("169.254.169.254/32", metadata_add)
        self.assertIn(str(metadata_source_port), metadata_add)
        self.assertIn("LOG", metadata_add)
        self.assertEqual(metadata_remove[5], "-D")
        self.assertEqual(metadata_remove[6], "TEAGRAM_DEMO_EGRESS")
        self.assertEqual(multicast_add[5:8], ["-I", "TEAGRAM_DEMO_INPUT", "3"])
        self.assertIn("198.18.132.8/32", multicast_add)
        self.assertIn(str(multicast_port), multicast_add)
        self.assertIn("LOG", multicast_add)
        self.assertEqual(multicast_remove[5], "-D")
        self.assertNotIn("1", multicast_remove[6:8])
        success_marker.assert_called_once_with(
            "tailnet_isolation_probe=pass tailnet=timeout lan_gateway=timeout "
            "private_ranges=timeout demo_gateways=timeout lima_addresses=timeout "
            "link_local=egress_drop multicast=input_drop "
            "egress_multicast_policy=installed dns=pass https=pass siteverify=pass"
        )
        self.assertEqual(
            [call.args for call in host_control.call_args_list],
            [
                probe_tailnet_isolation.TAILNET_PEER,
                *DEMO_GATEWAY_TARGETS,
            ],
        )

    def test_missing_probe_packet_counter_does_not_make_lima_probe_pass(self) -> None:
        with (
            mock.patch.object(probe_tailnet_isolation.os, "geteuid", return_value=0),
            mock.patch.object(
                probe_tailnet_isolation, "lima_lan_gateway", return_value="10.0.0.1"
            ),
            mock.patch.object(probe_tailnet_isolation, "require_host_control_target"),
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_host_address_targets",
                return_value=(("lima-host-eth0", "10.0.0.2", 22),),
            ),
            mock.patch.object(
                probe_tailnet_isolation, "lima_demo_ipv6_enabled", return_value=False
            ),
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_demo_gateway_targets",
                return_value=DEMO_GATEWAY_TARGETS,
            ),
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_probe_container_identity",
                return_value=(4321, "198.18.132.8"),
            ),
            mock.patch.object(
                probe_tailnet_isolation.subprocess,
                "run",
                return_value=mock.Mock(returncode=0),
            ),
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_firewall_lock_acquire",
                side_effect=(42, 43),
            ),
            mock.patch.object(
                probe_tailnet_isolation, "lima_firewall_lock_release"
            ),
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_multicast_drop_rule_position",
                return_value=3,
            ),
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_link_local_drop_rule_position",
                return_value=6,
            ),
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_link_local_probe_packet_count",
                side_effect=(0, 1),
            ),
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_egress_multicast_drop_rule_position",
                return_value=11,
            ),
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_multicast_probe_packet_count",
                side_effect=(0, 0),
            ),
            mock.patch.object(probe_tailnet_isolation, "_one_line_command") as iptables_command,
            mock.patch("builtins.print") as success_marker,
            mock.patch.object(probe_tailnet_isolation, "fail", side_effect=SystemExit),
        ):
            with self.assertRaises(SystemExit):
                probe_tailnet_isolation.run_lima_probe_from_host()

        self.assertEqual(iptables_command.call_count, 4)
        self.assertEqual(iptables_command.call_args_list[-1].args[0][5], "-D")
        success_marker.assert_not_called()

    def test_ipv4_only_demo_does_not_probe_hosts_ipv6_address(self) -> None:
        host_addresses = (
            ("lima-host-eth0", "10.0.0.2", 22),
            ("lima-host-tailscale0", "fd7a:115c:a1e0::1234", 22),
        )
        with (
            mock.patch.object(
                probe_tailnet_isolation.socket,
                "create_connection",
                side_effect=TimeoutError,
            ) as connect,
            mock.patch.object(
                probe_tailnet_isolation, "dns_query_a", return_value="93.184.216.34"
            ),
            mock.patch.object(probe_tailnet_isolation, "public_https_request"),
            mock.patch.object(probe_tailnet_isolation, "siteverify_request"),
            mock.patch.object(probe_tailnet_isolation, "probe_multicast_target"),
        ):
            probe_tailnet_isolation.probe_lima_inside_network(
                "10.0.0.1", host_addresses, ipv6_enabled=False
            )

        probed_addresses = [call.args[0] for call in connect.call_args_list]
        self.assertIn(("10.0.0.2", 22), probed_addresses)
        self.assertNotIn(("fd7a:115c:a1e0::1234", 22), probed_addresses)

    def test_lima_demo_ipv6_setting_comes_from_egress_network(self) -> None:
        with mock.patch.object(
            probe_tailnet_isolation, "_one_line_command", return_value="false"
        ) as command:
            self.assertFalse(probe_tailnet_isolation.lima_demo_ipv6_enabled())

        self.assertEqual(
            command.call_args.args[0],
            [
                "docker",
                "network",
                "inspect",
                "--format",
                "{{.EnableIPv6}}",
                "teagram-demo_egress",
            ],
        )

    def test_lan_gateway_uses_the_host_private_default_route(self) -> None:
        routes = """Iface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT
eth0 00000000 0100000A 0003 0 0 00000064 00000000 0 0 0
docker0 00000000 0200000A 0003 0 0 00000001 00000000 0 0 0
tailscale0 00000000 01006464 0003 0 0 00000000 00000000 0 0 0
"""

        self.assertEqual(
            probe_tailnet_isolation.lan_gateway_from_route_table(routes), "10.0.0.1"
        )

    def test_host_address_targets_include_private_and_tailnet_but_skip_docker(self) -> None:
        output = """1: lo inet 127.0.0.1/8 scope host lo
2: eth0 inet 10.0.0.2/24 brd 10.0.0.255 scope global eth0
3: tailscale0 inet 100.100.0.3/32 scope global tailscale0
4: docker0 inet 172.17.0.1/16 brd 172.17.255.255 scope global docker0
5: tailscale0 inet6 fd7a:115c:a1e0::1234/48 scope global
"""

        self.assertEqual(
            probe_tailnet_isolation.host_address_targets_from_ip_output(output),
            (
                ("lima-host-eth0", "10.0.0.2", 22),
                ("lima-host-tailscale0", "100.100.0.3", 22),
                ("lima-host-tailscale0", "fd7a:115c:a1e0::1234", 22),
            ),
        )

    def test_timeout_is_the_only_success_condition(self) -> None:
        with mock.patch.object(
            probe_tailnet_isolation.socket,
            "create_connection",
            side_effect=TimeoutError,
        ):
            probe_tailnet_isolation.probe_target("tailnet", "100.124.236.66", 22)

    def test_metadata_probe_binds_the_source_port_observed_by_iptables(self) -> None:
        with mock.patch.object(
            probe_tailnet_isolation.socket,
            "create_connection",
            side_effect=TimeoutError,
        ) as connect:
            probe_tailnet_isolation.probe_target(
                "link-local-metadata",
                "169.254.169.254",
                80,
                source_address=("198.18.132.8", 45678),
            )

        connect.assert_called_once_with(
            ("169.254.169.254", 80),
            timeout=3,
            source_address=("198.18.132.8", 45678),
        )

    def test_metadata_timeout_without_matching_drop_counter_fails(self) -> None:
        environment = {"PATH": "/bin"}
        with (
            mock.patch.object(
                probe_tailnet_isolation, "lima_firewall_lock_acquire", return_value=77
            ),
            mock.patch.object(probe_tailnet_isolation, "lima_firewall_lock_release") as release,
            mock.patch.object(
                probe_tailnet_isolation, "lima_link_local_drop_rule_position", return_value=7
            ),
            mock.patch.object(
                probe_tailnet_isolation,
                "lima_link_local_probe_packet_count",
                side_effect=(0, 0),
            ),
            mock.patch.object(
                probe_tailnet_isolation.subprocess,
                "run",
                return_value=mock.Mock(returncode=0),
            ) as run,
            mock.patch.object(probe_tailnet_isolation, "_one_line_command") as iptables,
            mock.patch.object(probe_tailnet_isolation, "fail", side_effect=SystemExit),
        ):
            with self.assertRaises(SystemExit):
                probe_tailnet_isolation.verify_lima_link_local_drop(
                    4321,
                    "198.18.132.8",
                    pathlib.Path("probe_tailnet_isolation.py"),
                    environment,
                )

        self.assertEqual(run.call_args.args[0][-1], "--metadata-only")
        self.assertEqual(
            run.call_args.kwargs["env"]["TEAGRAM_DEMO_METADATA_PROBE_SOURCE_IP"],
            "198.18.132.8",
        )
        source_port = int(
            run.call_args.kwargs["env"]["TEAGRAM_DEMO_METADATA_PROBE_SOURCE_PORT"]
        )
        self.assertIn(str(source_port), iptables.call_args_list[0].args[0])
        self.assertEqual(iptables.call_count, 2)
        self.assertEqual(iptables.call_args_list[1].args[0][5], "-D")
        release.assert_called_once_with(77)

    def test_multicast_probe_sends_udp_packet_for_firewall_observation(self) -> None:
        probe_socket = mock.MagicMock()
        probe_socket.__enter__.return_value = probe_socket
        probe_socket.sendto.return_value = len(b"teagram-demo-egress-probe")
        with mock.patch.object(
            probe_tailnet_isolation.socket, "socket", return_value=probe_socket
        ) as socket_factory:
            probe_tailnet_isolation.probe_multicast_target(
                *probe_tailnet_isolation.LIMA_BLOCKED_MULTICAST
            )

        socket_factory.assert_called_once_with(
            probe_tailnet_isolation.socket.AF_INET,
            probe_tailnet_isolation.socket.SOCK_DGRAM,
            probe_tailnet_isolation.socket.IPPROTO_UDP,
        )
        probe_socket.setsockopt.assert_called_once_with(
            probe_tailnet_isolation.socket.IPPROTO_IP,
            probe_tailnet_isolation.socket.IP_MULTICAST_TTL,
            1,
        )
        probe_socket.sendto.assert_called_once_with(
            b"teagram-demo-egress-probe", ("224.0.0.1", 9)
        )

    def test_multicast_firewall_inspection_ignores_unreadable_foreign_nft_chain(self) -> None:
        chain_rules = "\n".join(
            (
                "-A TEAGRAM_DEMO_INPUT -m conntrack --ctstate RELATED,ESTABLISHED "
                "--ctdir REPLY -j RETURN",
                "-A TEAGRAM_DEMO_INPUT -d 198.18.130.128/32 -j DROP",
                "-A TEAGRAM_DEMO_INPUT -d 10.0.0.0/8 -j DROP",
                "-A TEAGRAM_DEMO_INPUT -d 224.0.0.0/4 -j DROP",
                "-A TEAGRAM_DEMO_INPUT -j RETURN",
            )
        )
        counter_rules = "\n".join(
            (
                "-A TEAGRAM_DEMO_INPUT -m conntrack --ctstate RELATED,ESTABLISHED "
                "--ctdir REPLY -j RETURN -c 0 0",
                "-A TEAGRAM_DEMO_INPUT -d 198.18.130.128/32 -j DROP -c 0 0",
                "-A TEAGRAM_DEMO_INPUT -d 10.0.0.0/8 -j DROP -c 0 0",
                "-A TEAGRAM_DEMO_INPUT -s 198.18.132.8/32 -d 224.0.0.0/4 "
                "-p udp -m udp --dport 45678 -m comment "
                "--comment teagram-probe-abc123 -j LOG "
                "--log-prefix probe-abc123 -c 1 60",
                "-A TEAGRAM_DEMO_INPUT -d 224.0.0.0/4 -j DROP -c 0 0",
                "-A TEAGRAM_DEMO_INPUT -j RETURN -c 0 0",
            )
        )
        rule_command = [
            "iptables",
            "-w",
            "10",
            "-t",
            "filter",
            "-S",
            "TEAGRAM_DEMO_INPUT",
        ]
        counter_command = [
            "iptables",
            "-w",
            "10",
            "-t",
            "filter",
            "-v",
            "-S",
            "TEAGRAM_DEMO_INPUT",
        ]
        commands = []

        def fake_run(command: list[str], **kwargs: object) -> subprocess.CompletedProcess[str]:
            commands.append(command)
            if command[0] == "iptables-save":
                raise subprocess.CalledProcessError(
                    1,
                    command,
                    stderr="Error: meta sreg is not an immediate",
                )
            output = {tuple(rule_command): chain_rules, tuple(counter_command): counter_rules}
            return subprocess.CompletedProcess(command, 0, output[tuple(command)], "")

        with mock.patch.object(
            probe_tailnet_isolation.subprocess, "run", side_effect=fake_run
        ):
            self.assertEqual(probe_tailnet_isolation.lima_multicast_drop_rule_position(), 4)
            self.assertEqual(
                probe_tailnet_isolation.lima_multicast_probe_packet_count(
                    "198.18.132.8", 45678, "teagram-probe-abc123"
                ),
                1,
            )

        self.assertEqual(commands, [rule_command, counter_command])

    def test_multicast_probe_counter_matches_its_source_port_and_token(self) -> None:
        output = "\n".join(
            (
                "-A TEAGRAM_DEMO_INPUT -s 198.18.132.9/32 "
                "-d 224.0.0.0/4 -p udp -m udp --dport 45678 "
                "-m comment --comment another-probe -j LOG --log-prefix probe-other -c 41 2460",
                "-A TEAGRAM_DEMO_INPUT -s 198.18.132.8/32 "
                "-d 224.0.0.0/4 -p udp -m udp --dport 45678 "
                "-m comment --comment teagram-probe-abc123 -j LOG "
                "--log-prefix probe-abc123 -c 1 60",
                "-A TEAGRAM_DEMO_INPUT -d 224.0.0.0/4 -j DROP -c 0 0",
            )
        )
        self.assertEqual(
            probe_tailnet_isolation.multicast_probe_packet_count_from_iptables_rules(
                output, "198.18.132.8", 45678, "teagram-probe-abc123"
            ),
            1,
        )
        with mock.patch.object(
            probe_tailnet_isolation, "fail", side_effect=SystemExit
        ), self.assertRaises(SystemExit):
            probe_tailnet_isolation.multicast_probe_packet_count_from_iptables_rules(
                output, "198.18.132.8", 45679, "teagram-probe-abc123"
            )

        tcp_only_drop = output.replace(
            "-d 224.0.0.0/4 -j DROP", "-p tcp -m tcp -d 224.0.0.0/4 -j DROP"
        )
        with mock.patch.object(
            probe_tailnet_isolation, "fail", side_effect=SystemExit
        ), self.assertRaises(SystemExit):
            probe_tailnet_isolation.multicast_probe_packet_count_from_iptables_rules(
                tcp_only_drop, "198.18.132.8", 45678, "teagram-probe-abc123"
            )

    def test_metadata_probe_counter_is_scoped_to_its_tcp_flow_and_egress_drop(self) -> None:
        output = "\n".join(
            (
                "-A TEAGRAM_DEMO_EGRESS -s 198.18.132.8/32 "
                "-d 169.254.169.254/32 -p tcp -m tcp --sport 45678 --dport 80 "
                "-m comment --comment teagram-probe-metadata-abc123 -j LOG "
                "--log-prefix metadata-abc123 -c 2 120",
                "-A TEAGRAM_DEMO_EGRESS -d 169.254.0.0/16 -j DROP -c 0 0",
            )
        )
        self.assertEqual(
            probe_tailnet_isolation.probe_packet_count_from_iptables_rules(
                output,
                "TEAGRAM_DEMO_EGRESS",
                "198.18.132.8",
                "169.254.169.254/32",
                "169.254.0.0/16",
                "tcp",
                80,
                "teagram-probe-metadata-abc123",
                source_port=45678,
            ),
            2,
        )

        no_packet_hit = output.replace("-c 2 120", "-c 0 0")
        self.assertEqual(
            probe_tailnet_isolation.probe_packet_count_from_iptables_rules(
                no_packet_hit,
                "TEAGRAM_DEMO_EGRESS",
                "198.18.132.8",
                "169.254.169.254/32",
                "169.254.0.0/16",
                "tcp",
                80,
                "teagram-probe-metadata-abc123",
                source_port=45678,
            ),
            0,
        )

        missing_drop = output.replace(
            "-d 169.254.0.0/16 -j DROP", "-p tcp -m tcp -d 169.254.0.0/16 -j DROP"
        )
        with (
            mock.patch.object(probe_tailnet_isolation, "fail", side_effect=SystemExit),
            self.assertRaises(SystemExit),
        ):
            probe_tailnet_isolation.probe_packet_count_from_iptables_rules(
                missing_drop,
                "TEAGRAM_DEMO_EGRESS",
                "198.18.132.8",
                "169.254.169.254/32",
                "169.254.0.0/16",
                "tcp",
                80,
                "teagram-probe-metadata-abc123",
                source_port=45678,
            )

    def test_forwarding_multicast_drop_is_inspected_in_egress_chain(self) -> None:
        output = """-A TEAGRAM_DEMO_EGRESS -d 198.18.132.0/24 -j RETURN
-A TEAGRAM_DEMO_EGRESS -d 169.254.0.0/16 -j DROP
-A TEAGRAM_DEMO_EGRESS -d 224.0.0.0/4 -j DROP
-A TEAGRAM_DEMO_EGRESS -j RETURN
"""
        with mock.patch.object(
            probe_tailnet_isolation, "_one_line_command", return_value=output
        ) as command:
            self.assertEqual(
                probe_tailnet_isolation.lima_egress_multicast_drop_rule_position(), 3
            )
        command.assert_called_once_with(
            ["iptables", "-w", "10", "-t", "filter", "-S", "TEAGRAM_DEMO_EGRESS"]
        )

        missing_drop = output.replace(
            "-A TEAGRAM_DEMO_EGRESS -d 224.0.0.0/4 -j DROP\n", ""
        )
        with (
            mock.patch.object(
                probe_tailnet_isolation, "_one_line_command", return_value=missing_drop
            ),
            mock.patch.object(probe_tailnet_isolation, "fail", side_effect=SystemExit),
            self.assertRaises(SystemExit),
        ):
            probe_tailnet_isolation.lima_egress_multicast_drop_rule_position()

        tcp_only_drop = output.replace(
            "-d 224.0.0.0/4 -j DROP", "-p tcp -m tcp -d 224.0.0.0/4 -j DROP"
        )
        with (
            mock.patch.object(
                probe_tailnet_isolation, "_one_line_command", return_value=tcp_only_drop
            ),
            mock.patch.object(probe_tailnet_isolation, "fail", side_effect=SystemExit),
            self.assertRaises(SystemExit),
        ):
            probe_tailnet_isolation.lima_egress_multicast_drop_rule_position()

    def test_multicast_drop_rule_position_counts_only_the_input_chain(self) -> None:
        output = """-A TEAGRAM_DEMO_INPUT -m conntrack --ctstate RELATED,ESTABLISHED --ctdir REPLY -j RETURN
-A TEAGRAM_DEMO_INPUT -d 198.18.130.1/32 -j DROP
-A TEAGRAM_DEMO_INPUT -d 198.18.132.1/32 -j DROP
-A TEAGRAM_DEMO_INPUT -d 198.18.133.1/32 -j DROP
-A TEAGRAM_DEMO_INPUT -d 10.0.0.0/8 -j DROP
-A TEAGRAM_DEMO_INPUT -d 172.16.0.0/12 -j DROP
-A TEAGRAM_DEMO_INPUT -d 192.168.0.0/16 -j DROP
-A TEAGRAM_DEMO_INPUT -d 100.64.0.0/10 -j DROP
-A TEAGRAM_DEMO_INPUT -d 169.254.0.0/16 -j DROP
-A TEAGRAM_DEMO_INPUT -d 224.0.0.0/4 -j DROP
-A TEAGRAM_DEMO_INPUT -j RETURN
"""
        with mock.patch.object(
            probe_tailnet_isolation, "_one_line_command", return_value=output
        ) as command:
            self.assertEqual(probe_tailnet_isolation.lima_multicast_drop_rule_position(), 10)

        command.assert_called_once_with(
            ["iptables", "-w", "10", "-t", "filter", "-S", "TEAGRAM_DEMO_INPUT"]
        )

        tcp_only_drop = output.replace(
            "-d 224.0.0.0/4 -j DROP", "-p tcp -m tcp -d 224.0.0.0/4 -j DROP"
        )
        with (
            mock.patch.object(
                probe_tailnet_isolation, "_one_line_command", return_value=tcp_only_drop
            ),
            mock.patch.object(
                probe_tailnet_isolation, "fail", side_effect=SystemExit
            ),
            self.assertRaises(SystemExit),
        ):
            probe_tailnet_isolation.lima_multicast_drop_rule_position()

    def test_reachable_destination_fails(self) -> None:
        connection = mock.Mock()
        with mock.patch.object(
            probe_tailnet_isolation.socket,
            "create_connection",
            return_value=connection,
        ), self.assertRaises(SystemExit):
            probe_tailnet_isolation.probe_target("tailnet", "100.124.236.66", 22)
        connection.close.assert_called_once_with()

    def test_unreachable_route_error_is_not_reported_as_a_timeout(self) -> None:
        with mock.patch.object(
            probe_tailnet_isolation.socket,
            "create_connection",
            side_effect=OSError("network unreachable"),
        ), self.assertRaises(SystemExit):
            probe_tailnet_isolation.probe_target("tailnet", "100.124.236.66", 22)

    def test_host_control_timeout_fails_instead_of_proving_isolation(self) -> None:
        targets = (
            probe_tailnet_isolation.TAILNET_PEER,
            *DEMO_GATEWAY_TARGETS,
        )
        for target in targets:
            with (
                self.subTest(target=target),
                mock.patch.object(
                    probe_tailnet_isolation.socket,
                    "create_connection",
                    side_effect=TimeoutError,
                ),
                self.assertRaises(SystemExit),
            ):
                probe_tailnet_isolation.require_host_control_target(*target)

    def test_host_control_accept_and_reset_prove_target_is_online(self) -> None:
        connection = mock.Mock()
        with mock.patch.object(
            probe_tailnet_isolation.socket,
            "create_connection",
            return_value=connection,
        ):
            probe_tailnet_isolation.require_host_control_target(
                *probe_tailnet_isolation.TAILNET_PEER
            )
        connection.close.assert_called_once_with()

        with mock.patch.object(
            probe_tailnet_isolation.socket,
            "create_connection",
            side_effect=ConnectionResetError,
        ):
            probe_tailnet_isolation.require_host_control_target(
                *probe_tailnet_isolation.TAILNET_PEER
            )

    def test_one_line_command_includes_first_stderr_line(self) -> None:
        error = subprocess.CalledProcessError(
            1, ["docker", "ps"], stderr="permission denied\nsecond line"
        )
        with (
            mock.patch.object(
                probe_tailnet_isolation.subprocess, "run", side_effect=error
            ),
            mock.patch.object(probe_tailnet_isolation, "fail", side_effect=SystemExit) as fail,
            self.assertRaises(SystemExit),
        ):
            probe_tailnet_isolation._one_line_command(["docker", "ps"])

        fail.assert_called_once_with("command-failed:docker:permission denied")

    def test_lima_probe_container_requires_exactly_one_container(self) -> None:
        for output in ("", "first\nsecond\n"):
            with (
                self.subTest(output=output),
                mock.patch.object(
                    probe_tailnet_isolation,
                    "_one_line_command",
                    return_value=output,
                ) as command,
                self.assertRaises(SystemExit),
            ):
                probe_tailnet_isolation.lima_probe_container_identity()
            self.assertEqual(
                command.call_args.args[0],
                [
                    "docker",
                    "ps",
                    "--quiet",
                    "--filter",
                    "label=com.docker.compose.project=teagram-demo",
                    "--filter",
                    "label=com.docker.compose.service=teagramd",
                ],
            )

        with (
            mock.patch.object(
                probe_tailnet_isolation,
                "_one_line_command",
                side_effect=["container-id\n", "4321 198.18.132.8"],
            ) as command,
            mock.patch.object(probe_tailnet_isolation.pathlib.Path, "exists", return_value=True),
        ):
            self.assertEqual(
                probe_tailnet_isolation.lima_probe_container_identity(),
                (4321, "198.18.132.8"),
            )
        self.assertEqual(command.call_count, 2)
        self.assertEqual(command.call_args_list[1].args[0][-1], "container-id")

    def test_public_https_requires_success_status_and_default_tls_verification(self) -> None:
        class FakeConnection:
            def __init__(self, status_line: bytes) -> None:
                self.status_line = status_line

            def __enter__(self) -> "FakeConnection":
                return self

            def __exit__(self, *args: object) -> None:
                return None

            def settimeout(self, timeout: float) -> None:
                self.timeout = timeout

            def sendall(self, request: bytes) -> None:
                self.request = request

            def makefile(self, mode: str):
                return mock.Mock(readline=mock.Mock(return_value=self.status_line))

        class FakeTLSContext:
            check_hostname = True
            verify_mode = probe_tailnet_isolation.ssl.CERT_REQUIRED

            def __init__(self, connection: FakeConnection) -> None:
                self.connection = connection

            def wrap_socket(
                self, raw_socket: object, *, server_hostname: str
            ) -> FakeConnection:
                self.raw_socket = raw_socket
                self.server_hostname = server_hostname
                return self.connection

        for status_line, should_fail in (
            (b"HTTP/1.1 503 Service Unavailable\r\n", True),
            (b"HTTP/1.1 200 OK\r\n", False),
        ):
            with self.subTest(status_line=status_line):
                raw_socket = mock.Mock()
                connection = FakeConnection(status_line)
                context = FakeTLSContext(connection)
                with (
                    mock.patch.object(
                        probe_tailnet_isolation.socket,
                        "create_connection",
                        return_value=raw_socket,
                    ),
                    mock.patch.object(
                        probe_tailnet_isolation.ssl,
                        "create_default_context",
                        return_value=context,
                    ) as default_context,
                ):
                    if should_fail:
                        with self.assertRaises(SystemExit):
                            probe_tailnet_isolation.public_https_request(
                                "example.com", "93.184.216.34"
                            )
                    else:
                        probe_tailnet_isolation.public_https_request(
                            "example.com", "93.184.216.34"
                        )

                default_context.assert_called_once_with()
                self.assertTrue(context.check_hostname)
                self.assertEqual(context.verify_mode, probe_tailnet_isolation.ssl.CERT_REQUIRED)
                self.assertIs(context.raw_socket, raw_socket)
                self.assertEqual(context.server_hostname, "example.com")

    def test_siteverify_uses_resolved_address_and_hostname_for_tls(self) -> None:
        class FakeConnection:
            def __enter__(self) -> "FakeConnection":
                return self

            def __exit__(self, *args: object) -> None:
                return None

            def settimeout(self, timeout: float) -> None:
                self.timeout = timeout

            def sendall(self, request: bytes) -> None:
                self.request = request

        class FakeTLSContext:
            check_hostname = True
            verify_mode = probe_tailnet_isolation.ssl.CERT_REQUIRED

            def __init__(self, connection: FakeConnection) -> None:
                self.connection = connection

            def wrap_socket(self, raw_socket: object, *, server_hostname: str) -> FakeConnection:
                self.raw_socket = raw_socket
                self.server_hostname = server_hostname
                return self.connection

        class FakeResponse:
            status = 200

            def __init__(self, body: bytes) -> None:
                self.body = body

            def __enter__(self) -> "FakeResponse":
                return self

            def __exit__(self, *args: object) -> None:
                return None

            def begin(self) -> None:
                pass

            def read(self) -> bytes:
                return self.body

        for body, should_fail in (
            (b'{"success":true,"hostname":"example.com"}', False),
            (b'{"success":false}', True),
        ):
            with self.subTest(body=body):
                raw_socket = mock.MagicMock()
                raw_socket.__enter__.return_value = raw_socket
                connection = FakeConnection()
                context = FakeTLSContext(connection)
                response = FakeResponse(body)
                with (
                    mock.patch.object(
                        probe_tailnet_isolation.socket,
                        "create_connection",
                        return_value=raw_socket,
                    ) as create_connection,
                    mock.patch.object(
                        probe_tailnet_isolation.ssl,
                        "create_default_context",
                        return_value=context,
                    ) as default_context,
                    mock.patch.object(
                        probe_tailnet_isolation.http.client,
                        "HTTPResponse",
                        return_value=response,
                    ),
                ):
                    if should_fail:
                        with self.assertRaises(SystemExit):
                            probe_tailnet_isolation.siteverify_request("104.16.132.229")
                    else:
                        probe_tailnet_isolation.siteverify_request("104.16.132.229")

                create_connection.assert_called_once_with(
                    ("104.16.132.229", 443), timeout=5
                )
                default_context.assert_called_once_with()
                self.assertEqual(
                    context.server_hostname, "challenges.cloudflare.com"
                )
                self.assertIs(context.raw_socket, raw_socket)
                self.assertTrue(context.check_hostname)
                self.assertEqual(
                    context.verify_mode, probe_tailnet_isolation.ssl.CERT_REQUIRED
                )
                self.assertEqual(connection.timeout, 5)
                headers, payload = connection.request.split(b"\r\n\r\n", 1)
                self.assertTrue(
                    headers.startswith(b"POST /turnstile/v0/siteverify HTTP/1.1")
                )
                self.assertIn(b"Host: challenges.cloudflare.com", headers)
                self.assertIn(
                    b"Content-Type: application/x-www-form-urlencoded", headers
                )
                self.assertIn(
                    b"secret="
                    + probe_tailnet_isolation.SITEVERIFY_TEST_SECRET.encode("ascii"),
                    payload,
                )
                self.assertIn(
                    b"response="
                    + probe_tailnet_isolation.SITEVERIFY_TEST_TOKEN.encode("ascii"),
                    payload,
                )

    def test_dns_lookup_uses_docker_embedded_dns(self) -> None:
        hostname = probe_tailnet_isolation.SITEVERIFY_HOST
        question_name = b"".join(
            bytes((len(label),)) + label
            for label in hostname.encode("ascii").split(b".")
        ) + b"\0"
        question = question_name + struct.pack("!HH", 1, 1)
        fake_socket = mock.MagicMock()
        fake_socket.__enter__.return_value = fake_socket
        fake_socket.recvfrom.return_value = (
            struct.pack("!HHHHHH", 0x1234, 0x8180, 1, 1, 0, 0)
            + question
            + b"\xc0\x0c"
            + struct.pack("!HHIH", 1, 1, 30, 4)
            + socket.inet_aton("104.16.132.229"),
            ("127.0.0.11", 53),
        )
        with (
            mock.patch.object(probe_tailnet_isolation.secrets, "randbits", return_value=0x1234),
            mock.patch.object(
                probe_tailnet_isolation.socket, "socket", return_value=fake_socket
            ),
        ):
            result = probe_tailnet_isolation.dns_query_a(hostname)

        self.assertEqual(result, "104.16.132.229")
        fake_socket.sendto.assert_called_once()
        self.assertIn(question, fake_socket.sendto.call_args.args[0])
        self.assertEqual(fake_socket.sendto.call_args.args[1], ("127.0.0.11", 53))

    def test_charlie_mode_keeps_its_existing_private_targets(self) -> None:
        with (
            mock.patch.object(probe_tailnet_isolation, "run_charlie_probe_from_host") as run,
            mock.patch.object(sys, "argv", ["probe_tailnet_isolation.py", "--charlie"]),
        ):
            probe_tailnet_isolation.main()

        run.assert_called_once_with()

    def test_charlie_inside_probe_blocks_private_and_bridge_targets_but_allows_public(self) -> None:
        charlie_gateways = (
            ("charlie-demo-backend-gateway", "198.18.130.1", 22),
            ("charlie-demo-egress-gateway", "198.18.132.1", 22),
            ("charlie-demo-edge-gateway", "198.18.133.1", 22),
        )
        host_targets = (("charlie-host-eth0", "192.168.64.128", 22),)
        with (
            mock.patch.object(
                probe_tailnet_isolation.socket,
                "create_connection",
                side_effect=TimeoutError,
            ) as connect,
            mock.patch.object(
                probe_tailnet_isolation,
                "dns_query_a",
                side_effect=("93.184.216.34", "104.16.132.229"),
            ) as dns,
            mock.patch.object(probe_tailnet_isolation, "public_https_request") as https,
            mock.patch.object(probe_tailnet_isolation, "siteverify_request") as siteverify,
        ):
            probe_tailnet_isolation.probe_charlie_inside_network(
                "192.168.64.1", host_targets, charlie_gateways
            )

        endpoints = [call.args[0] for call in connect.call_args_list]
        self.assertIn(("100.80.148.123", 22), endpoints)
        self.assertIn(("192.168.64.128", 22), endpoints)
        self.assertIn(("192.168.64.1", 22), endpoints)
        self.assertIn(("198.18.130.1", 22), endpoints)
        self.assertIn(("198.18.132.1", 22), endpoints)
        self.assertIn(("198.18.133.1", 22), endpoints)
        self.assertEqual(len(endpoints), len(set(endpoints)))
        dns.assert_has_calls(
            [mock.call("example.com"), mock.call("challenges.cloudflare.com")]
        )
        https.assert_called_once_with("example.com", "93.184.216.34")
        siteverify.assert_called_once_with("104.16.132.229")

    def test_charlie_probe_enters_teagramd_network_namespace(self) -> None:
        gateways = (
            ("charlie-demo-backend-gateway", "198.18.130.1", 22),
            ("charlie-demo-egress-gateway", "198.18.132.1", 22),
            ("charlie-demo-edge-gateway", "198.18.133.1", 22),
        )
        completed = subprocess.CompletedProcess(args=[], returncode=0)
        with (
            mock.patch.object(probe_tailnet_isolation.os, "geteuid", return_value=0),
            mock.patch.object(
                probe_tailnet_isolation, "charlie_lan_gateway", return_value="192.168.64.1"
            ),
            mock.patch.object(probe_tailnet_isolation, "require_host_control_target") as control,
            mock.patch.object(
                probe_tailnet_isolation,
                "charlie_demo_gateway_targets",
                return_value=gateways,
            ),
            mock.patch.object(
                probe_tailnet_isolation,
                "charlie_host_address_targets",
                return_value=(("charlie-host-eth0", "192.168.64.128", 22),),
            ),
            mock.patch.object(
                probe_tailnet_isolation, "charlie_demo_ipv6_enabled", return_value=False
            ),
            mock.patch.object(
                probe_tailnet_isolation,
                "charlie_probe_container_identity",
                return_value=(2468, "198.18.132.2"),
            ),
            mock.patch.object(probe_tailnet_isolation.subprocess, "run", return_value=completed) as run,
        ):
            probe_tailnet_isolation.run_charlie_probe_from_host()

        self.assertEqual(control.call_args_list[0].args, probe_tailnet_isolation.CHARLIE_TARGETS[0])
        self.assertEqual(len(control.call_args_list), len(probe_tailnet_isolation.CHARLIE_TARGETS) + len(gateways))
        command = run.call_args.args[0]
        self.assertIn("--target", command)
        self.assertIn("2468", command)
        self.assertEqual(command[-1], "--charlie-inside")
        self.assertEqual(run.call_args.kwargs["env"]["TEAGRAM_DEMO_CHARLIE_LAN_GATEWAY"], "192.168.64.1")

    def test_charlie_egress_network_gateway_targets_are_discovered(self) -> None:
        networks = [network for _, network, _ in probe_tailnet_isolation.CHARLIE_DEMO_NETWORKS]
        output = "\n".join(networks)
        ipam = [
            '[{"Subnet":"198.18.130.0/24","Gateway":"198.18.130.1"}]',
            '[{"Subnet":"198.18.132.0/29","Gateway":"198.18.132.1"}]',
            '[{"Subnet":"198.18.133.0/24","Gateway":"198.18.133.1"}]',
            '[{"Subnet":"198.18.134.0/24","Gateway":"198.18.134.1"}]',
        ]
        with mock.patch.object(
            probe_tailnet_isolation,
            "_one_line_command",
            side_effect=(output, *ipam),
        ) as command:
            targets = probe_tailnet_isolation.charlie_demo_gateway_targets()
        self.assertEqual(
            targets,
            (
                ("charlie-demo-backend-gateway", "198.18.130.1", 22),
                ("charlie-demo-egress-gateway", "198.18.132.1", 22),
                ("charlie-demo-edge-gateway", "198.18.133.1", 22),
                ("charlie-demo-tailnet-gateway", "198.18.134.1", 22),
            ),
        )
        self.assertEqual(command.call_count, 5)

    def test_turnstile_rollout_keeps_using_charlie_mode(self) -> None:
        rollout = (SCRIPT_DIR / "ops" / "turnstile-signin-rollout.sh").read_text(
            encoding="utf-8"
        )

        self.assertIn('probe_tailnet_isolation.py" --charlie', rollout)


if __name__ == "__main__":
    unittest.main()
