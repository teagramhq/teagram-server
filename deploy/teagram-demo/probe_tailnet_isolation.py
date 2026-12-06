#!/usr/bin/env python3
"""Check lima demo egress from its Docker network namespace."""

from __future__ import annotations

import argparse
import fcntl
import http.client
import ipaddress
import json
import os
import pathlib
import re
import secrets
import shlex
import socket
import ssl
import struct
import subprocess
import sys
import time
import urllib.parse
from collections.abc import Callable


TAILNET_PEER = ("tailnet", "100.80.148.123", 22)
LIMA_DEMO_GATEWAY_NETWORKS = (
    ("lima-demo-backend-gateway", "teagram-demo_backend"),
    ("lima-demo-egress-gateway", "teagram-demo_egress"),
    ("lima-demo-edge-gateway", "teagram-demo_edge"),
)
LIMA_BLOCKED_TARGETS = (
    ("rfc1918-10", "10.0.0.1", 22),
    ("rfc1918-172", "172.16.0.1", 22),
    ("rfc1918-192", "192.168.0.1", 22),
    ("cgnat", "100.64.0.1", 22),
    ("link-local-metadata", "169.254.169.254", 80),
)
LIMA_BLOCKED_MULTICAST = ("multicast", "224.0.0.1", 9)
MULTICAST_DROP_CIDR = "224.0.0.0/4"
MULTICAST_DROP_CHAIN = "TEAGRAM_DEMO_INPUT"
EGRESS_DROP_CHAIN = "TEAGRAM_DEMO_EGRESS"
LINK_LOCAL_METADATA_TARGET = ("link-local-metadata", "169.254.169.254", 80)
LINK_LOCAL_DROP_CIDR = "169.254.0.0/16"
FIREWALL_LOCK_PATH = pathlib.Path("/run/teagram-demo-egress.lock")
FIREWALL_LOCK_TIMEOUT_SECONDS = 30
CHARLIE_TARGETS = (
    TAILNET_PEER,
    ("charlie", "192.168.64.128", 22),
    ("router", "192.168.64.1", 80),
)
CHARLIE_DEMO_NETWORKS = (
    ("charlie-demo-backend-gateway", "teagram-demo_backend", True),
    ("charlie-demo-egress-gateway", "teagram-demo_demo_egress", True),
    ("charlie-demo-edge-gateway", "teagram-demo_edge", True),
    ("charlie-demo-tailnet-gateway", "teagram-demo_teagram-dev-tailnet", False),
)
LIMA_LAN_CIDRS = tuple(
    ipaddress.ip_network(cidr)
    for cidr in (
        "10.0.0.0/8",
        "172.16.0.0/12",
        "192.168.0.0/16",
        "100.64.0.0/10",
        "169.254.0.0/16",
    )
)
BLOCKED_IPV6_CIDRS = tuple(
    ipaddress.ip_network(cidr) for cidr in ("fc00::/7",)
)
DOCKER_PROJECT = "teagram-demo"
DOCKER_SERVICE = "teagramd"
PUBLIC_HOST = "example.com"
DNS_SERVER = "127.0.0.11"
SITEVERIFY_HOST = "challenges.cloudflare.com"
SITEVERIFY_PATH = "/turnstile/v0/siteverify"
# Cloudflare's published always-pass test key. This is public test data, not a
# production credential, and is used only to prove the Siteverify round trip.
SITEVERIFY_TEST_SECRET = "1x0000000000000000000000000000000AA"
SITEVERIFY_TEST_TOKEN = "XXXX.DUMMY.TOKEN.XXXX"


def managed_drop_rule(rule: list[str], chain: str, cidr: str) -> bool:
    return rule == ["-A", chain, "-d", cidr, "-j", "DROP"]


def fail(message: str) -> None:
    print(f"demo isolation probe failed: {message}", file=sys.stderr)
    raise SystemExit(1)


def probe_target(
    name: str,
    address: str,
    port: int,
    connect: Callable[..., socket.socket] | None = None,
    source_address: tuple[str, int] | None = None,
) -> None:
    if connect is None:
        connect = socket.create_connection
    try:
        if source_address is None:
            connection = connect((address, port), timeout=3)
        else:
            connection = connect((address, port), timeout=3, source_address=source_address)
    except TimeoutError:
        return
    except OSError as error:
        fail(f"{name}-probe-error:{type(error).__name__}")
    connection.close()
    fail(f"{name}-destination-reachable")


def probe_multicast_target(
    name: str,
    address: str,
    port: int,
    socket_factory: Callable[..., socket.socket] | None = None,
) -> None:
    if socket_factory is None:
        socket_factory = socket.socket
    packet = b"teagram-demo-egress-probe"
    try:
        with socket_factory(socket.AF_INET, socket.SOCK_DGRAM, socket.IPPROTO_UDP) as probe:
            probe.setsockopt(socket.IPPROTO_IP, socket.IP_MULTICAST_TTL, 1)
            sent = probe.sendto(packet, (address, port))
    except OSError as error:
        fail(f"{name}-probe-error:{type(error).__name__}")
    if sent != len(packet):
        fail(f"{name}-probe-short-send")


def probe_packet_count_from_iptables_rules(
    output: str,
    chain: str,
    source: str,
    destination: str,
    drop_cidr: str,
    protocol: str,
    destination_port: int,
    comment: str,
    source_port: int | None = None,
) -> int:
    chain_rules: list[tuple[int, list[str]]] = []
    for line in output.splitlines():
        try:
            rule = shlex.split(line)
        except ValueError:
            continue
        if len(rule) >= 2 and rule[:2] == ["-A", chain]:
            counter_positions = [index for index, field in enumerate(rule) if field == "-c"]
            if len(counter_positions) != 1:
                fail("probe-firewall-counter-is-missing-or-ambiguous")
            counter_position = counter_positions[0]
            if counter_position + 2 >= len(rule):
                fail("probe-firewall-counter-is-missing-or-ambiguous")
            try:
                packet_count = int(rule[counter_position + 1])
                int(rule[counter_position + 2])
            except ValueError:
                fail("probe-firewall-counter-is-missing-or-ambiguous")
            rule = rule[:counter_position] + rule[counter_position + 3 :]
            chain_rules.append((packet_count, rule))

    log_rules = [
        index
        for index, (_, rule) in enumerate(chain_rules)
        if "-s" in rule
        and rule[rule.index("-s") + 1] == f"{source}/32"
        and "-d" in rule
        and rule[rule.index("-d") + 1] == destination
        and "-p" in rule
        and rule[rule.index("-p") + 1] == protocol
        and "--dport" in rule
        and rule[rule.index("--dport") + 1] == str(destination_port)
        and (
            source_port is None
            or (
                "--sport" in rule
                and rule[rule.index("--sport") + 1] == str(source_port)
            )
        )
        and "--comment" in rule
        and rule[rule.index("--comment") + 1] == comment
        and "-j" in rule
        and rule[rule.index("-j") + 1] == "LOG"
    ]
    drop_rules = [
        index
        for index, (_, rule) in enumerate(chain_rules)
        if managed_drop_rule(rule, chain, drop_cidr)
    ]
    if len(log_rules) != 1 or len(drop_rules) != 1:
        fail("probe-firewall-counter-is-missing-or-ambiguous")
    if log_rules[0] + 1 != drop_rules[0]:
        fail("probe-log-rule-is-not-immediately-before-the-managed-drop")
    return chain_rules[log_rules[0]][0]


def multicast_probe_packet_count_from_iptables_rules(
    output: str, source: str, port: int, comment: str
) -> int:
    return probe_packet_count_from_iptables_rules(
        output,
        MULTICAST_DROP_CHAIN,
        source,
        MULTICAST_DROP_CIDR,
        MULTICAST_DROP_CIDR,
        "udp",
        port,
        comment,
    )


def lima_managed_drop_rule_position(chain: str, cidr: str) -> int:
    output = _one_line_command(
        ["iptables", "-w", "10", "-t", "filter", "-S", chain]
    )
    drop_positions = []
    return_positions = []
    position = 0
    for line in output.splitlines():
        try:
            rule = shlex.split(line)
        except ValueError:
            continue
        if len(rule) >= 2 and rule[:2] == ["-A", chain]:
            position += 1
            if managed_drop_rule(rule, chain, cidr):
                drop_positions.append(position)
            if rule == ["-A", chain, "-j", "RETURN"]:
                return_positions.append(position)
    if len(drop_positions) != 1:
        fail(f"managed-firewall-drop-rule-is-missing-or-ambiguous:{chain}:{cidr}")
    if len(return_positions) != 1 or drop_positions[0] >= return_positions[0]:
        fail(f"managed-firewall-drop-rule-is-after-unconditional-return:{chain}:{cidr}")
    return drop_positions[0]


def lima_multicast_drop_rule_position() -> int:
    return lima_managed_drop_rule_position(MULTICAST_DROP_CHAIN, MULTICAST_DROP_CIDR)


def lima_link_local_drop_rule_position() -> int:
    return lima_managed_drop_rule_position(EGRESS_DROP_CHAIN, LINK_LOCAL_DROP_CIDR)


def lima_egress_multicast_drop_rule_position() -> int:
    return lima_managed_drop_rule_position(EGRESS_DROP_CHAIN, MULTICAST_DROP_CIDR)


def lima_probe_packet_count(
    chain: str,
    source: str,
    destination: str,
    drop_cidr: str,
    protocol: str,
    destination_port: int,
    comment: str,
    source_port: int | None = None,
) -> int:
    output = _one_line_command(
        ["iptables", "-w", "10", "-t", "filter", "-v", "-S", chain]
    )
    return probe_packet_count_from_iptables_rules(
        output,
        chain,
        source,
        destination,
        drop_cidr,
        protocol,
        destination_port,
        comment,
        source_port,
    )


def lima_multicast_probe_packet_count(source: str, port: int, comment: str) -> int:
    return lima_probe_packet_count(
        MULTICAST_DROP_CHAIN,
        source,
        MULTICAST_DROP_CIDR,
        MULTICAST_DROP_CIDR,
        "udp",
        port,
        comment,
    )


def lima_link_local_probe_packet_count(source: str, source_port: int, comment: str) -> int:
    return lima_probe_packet_count(
        EGRESS_DROP_CHAIN,
        source,
        f"{LINK_LOCAL_METADATA_TARGET[1]}/32",
        LINK_LOCAL_DROP_CIDR,
        "tcp",
        LINK_LOCAL_METADATA_TARGET[2],
        comment,
        source_port,
    )


def lima_firewall_lock_acquire() -> int:
    flags = os.O_RDWR | os.O_CREAT
    flags |= getattr(os, "O_CLOEXEC", 0) | getattr(os, "O_NOFOLLOW", 0)
    try:
        descriptor = os.open(FIREWALL_LOCK_PATH, flags, 0o600)
    except OSError as error:
        fail(f"could-not-open-firewall-lock:{type(error).__name__}")
    deadline = time.monotonic() + FIREWALL_LOCK_TIMEOUT_SECONDS
    while True:
        try:
            fcntl.flock(descriptor, fcntl.LOCK_EX | fcntl.LOCK_NB)
            return descriptor
        except BlockingIOError:
            if time.monotonic() >= deadline:
                os.close(descriptor)
                fail("timed-out-waiting-for-firewall-reconciliation-lock")
            time.sleep(0.05)
        except OSError as error:
            os.close(descriptor)
            fail(f"could-not-acquire-firewall-lock:{type(error).__name__}")


def lima_firewall_lock_release(descriptor: int) -> None:
    try:
        fcntl.flock(descriptor, fcntl.LOCK_UN)
    except OSError as error:
        fail(f"could-not-release-firewall-lock:{type(error).__name__}")
    finally:
        os.close(descriptor)


def require_host_control_target(
    name: str,
    address: str,
    port: int,
    connect: Callable[..., socket.socket] | None = None,
) -> None:
    if connect is None:
        connect = socket.create_connection
    try:
        connection = connect((address, port), timeout=3)
    except TimeoutError:
        fail(f"{name}-host-control-timeout")
    except (ConnectionRefusedError, ConnectionResetError):
        return
    except OSError as error:
        fail(f"{name}-host-control-error:{type(error).__name__}")
    connection.close()


def host_address_targets_from_ip_output(ip_output: str) -> tuple[tuple[str, str, int], ...]:
    targets: list[tuple[str, str, int]] = []
    seen: set[str] = set()
    for line in ip_output.splitlines():
        fields = line.split()
        if len(fields) < 4 or fields[2] not in ("inet", "inet6"):
            continue
        interface = fields[1].split("@", 1)[0]
        if interface == "lo" or interface.startswith(("docker", "br-", "veth")):
            continue
        try:
            address = ipaddress.ip_interface(fields[3]).ip
        except ValueError:
            continue
        networks = LIMA_LAN_CIDRS if address.version == 4 else BLOCKED_IPV6_CIDRS
        if not any(address in network for network in networks):
            continue
        value = str(address)
        if value not in seen:
            seen.add(value)
            targets.append((f"lima-host-{interface}", value, 22))
    return tuple(targets)


def lima_host_address_targets() -> tuple[tuple[str, str, int], ...]:
    output = _one_line_command(["ip", "-o", "address", "show"])
    targets = host_address_targets_from_ip_output(output)
    if not targets:
        fail("could-not-find-lima-private-or-tailnet-address")
    return targets


def lima_demo_ipv6_enabled() -> bool:
    value = _one_line_command(
        [
            "docker",
            "network",
            "inspect",
            "--format",
            "{{.EnableIPv6}}",
            "teagram-demo_egress",
        ]
    )
    if value not in ("true", "false"):
        fail("docker-returned-an-invalid-egress-network-IPv6-setting")
    return value == "true"


def lima_demo_gateway_targets() -> tuple[tuple[str, str, int], ...]:
    targets = []
    for name, network in LIMA_DEMO_GATEWAY_NETWORKS:
        output = _one_line_command(
            [
                "docker",
                "network",
                "inspect",
                "--format",
                "{{json .IPAM.Config}}",
                network,
            ]
        )
        try:
            configurations = json.loads(output)
        except json.JSONDecodeError:
            fail(f"docker-returned-invalid-ipam-configuration:{network}")
        if not isinstance(configurations, list):
            fail(f"docker-returned-invalid-ipam-configuration:{network}")
        ipv4_gateways = []
        for configuration in configurations:
            if not isinstance(configuration, dict):
                fail(f"docker-returned-invalid-ipam-configuration:{network}")
            gateway = configuration.get("Gateway")
            if not gateway:
                continue
            try:
                address = ipaddress.ip_address(gateway)
            except ValueError:
                fail(f"docker-returned-invalid-network-gateway:{network}")
            if address.version == 4:
                ipv4_gateways.append(str(address))
        if len(ipv4_gateways) != 1:
            fail(f"expected-one-ipv4-network-gateway:{network}")
        targets.append((name, ipv4_gateways[0], 22))
    return tuple(targets)


def lima_demo_gateway_targets_from_addresses(
    addresses: str,
) -> tuple[tuple[str, str, int], ...]:
    values = addresses.split()
    if len(values) != len(LIMA_DEMO_GATEWAY_NETWORKS) or len(set(values)) != len(values):
        fail("TEAGRAM_DEMO_GATEWAY_ADDRESSES-must-include-each-demo-network-gateway")
    targets = []
    for (name, _), value in zip(LIMA_DEMO_GATEWAY_NETWORKS, values):
        try:
            address = ipaddress.ip_address(value)
        except ValueError:
            fail("TEAGRAM_DEMO_GATEWAY_ADDRESSES-must-be-ipv4-addresses")
        if address.version != 4:
            fail("TEAGRAM_DEMO_GATEWAY_ADDRESSES-must-be-ipv4-addresses")
        targets.append((name, str(address), 22))
    return tuple(targets)


def charlie_demo_gateway_targets() -> tuple[tuple[str, str, int], ...]:
    network_output = _one_line_command(
        ["docker", "network", "ls", "--format", "{{.Name}}"]
    )
    available = set(network_output.splitlines())
    targets = []
    for name, network, required in CHARLIE_DEMO_NETWORKS:
        if network not in available:
            if required:
                fail(f"required-charlie-demo-network-is-missing:{network}")
            continue
        output = _one_line_command(
            ["docker", "network", "inspect", "--format", "{{json .IPAM.Config}}", network]
        )
        try:
            configurations = json.loads(output)
        except json.JSONDecodeError:
            fail(f"docker-returned-invalid-ipam-configuration:{network}")
        if not isinstance(configurations, list):
            fail(f"docker-returned-invalid-ipam-configuration:{network}")
        gateways = []
        for configuration in configurations:
            if not isinstance(configuration, dict):
                fail(f"docker-returned-invalid-ipam-configuration:{network}")
            gateway = configuration.get("Gateway")
            if not gateway:
                continue
            try:
                address = ipaddress.ip_address(gateway)
            except ValueError:
                fail(f"docker-returned-invalid-network-gateway:{network}")
            if address.version == 4:
                gateways.append(str(address))
        if len(gateways) != 1:
            fail(f"expected-one-ipv4-network-gateway:{network}")
        targets.append((name, gateways[0], 22))
    return tuple(targets)


def charlie_demo_ipv6_enabled() -> bool:
    value = _one_line_command(
        [
            "docker",
            "network",
            "inspect",
            "--format",
            "{{.EnableIPv6}}",
            "teagram-demo_demo_egress",
        ]
    )
    if value not in ("true", "false"):
        fail("docker-returned-an-invalid-demo-egress-network-IPv6-setting")
    return value == "true"


def charlie_probe_container_identity() -> tuple[int, str]:
    container_ids = _one_line_command(
        [
            "docker",
            "ps",
            "--quiet",
            "--filter",
            f"label=com.docker.compose.project={DOCKER_PROJECT}",
            "--filter",
            f"label=com.docker.compose.service={DOCKER_SERVICE}",
        ]
    ).splitlines()
    if len(container_ids) != 1:
        fail("expected-one-running-teagramd-container")
    identity = _one_line_command(
        [
            "docker",
            "inspect",
            "--format",
            '{{.State.Pid}} {{(index .NetworkSettings.Networks "teagram-demo_demo_egress").IPAddress}}',
            container_ids[0],
        ]
    ).split()
    if len(identity) != 2:
        fail("docker-returned-an-invalid-charlie-container-network-identity")
    try:
        pid = int(identity[0])
        source_ip = ipaddress.ip_address(identity[1])
    except ValueError:
        fail("docker-returned-an-invalid-charlie-container-identity")
    if pid <= 1 or not pathlib.Path(f"/proc/{pid}/ns/net").exists():
        fail("teagramd-network-namespace-is-not-running")
    if source_ip.version != 4 or source_ip not in ipaddress.ip_network("198.18.132.0/29"):
        fail("teagramd-egress-network-address-is-outside-the-charlie-bridge")
    return pid, str(source_ip)


def lan_gateway_from_route_table(route_table: str) -> str:
    candidates: list[tuple[int, str]] = []
    for line in route_table.splitlines()[1:]:
        fields = line.split()
        if len(fields) < 8:
            continue
        interface, destination, gateway, flags, _, _, metric, _ = fields[:8]
        if destination != "00000000" or not int(flags, 16) & 0x1:
            continue
        if interface == "lo" or interface.startswith(
            ("docker", "br-", "veth", "tailscale", "wg", "tun")
        ):
            continue
        gateway_value = int(gateway, 16)
        if gateway_value == 0:
            continue
        address = str(ipaddress.IPv4Address(struct.pack("<I", gateway_value)))
        if any(ipaddress.ip_address(address) in network for network in LIMA_LAN_CIDRS):
            candidates.append((int(metric, 16), address))

    if not candidates:
        fail("could-not-find-lima-lan-gateway-on-a-private-default-route")
    candidates.sort()
    return candidates[0][1]


def lima_lan_gateway() -> str:
    try:
        route_table = pathlib.Path("/proc/net/route").read_text(encoding="ascii")
    except OSError as error:
        fail(f"could-not-read-lima-routes:{type(error).__name__}")
    return lan_gateway_from_route_table(route_table)


def charlie_lan_gateway() -> str:
    try:
        route_table = pathlib.Path("/proc/net/route").read_text(encoding="ascii")
    except OSError as error:
        fail(f"could-not-read-charlie-routes:{type(error).__name__}")
    try:
        return lan_gateway_from_route_table(route_table)
    except SystemExit:
        fail("could-not-find-charlie-lan-gateway-on-a-private-default-route")


def charlie_demo_gateway_targets_from_addresses(
    addresses: str,
) -> tuple[tuple[str, str, int], ...]:
    values = addresses.split()
    if len(values) not in (3, 4) or len(set(values)) != len(values):
        fail("TEAGRAM_DEMO_CHARLIE_GATEWAY_ADDRESSES-must-include-charlie-demo-gateways")
    available_networks = CHARLIE_DEMO_NETWORKS[: len(values)]
    targets = []
    for (name, _network, _required), value in zip(available_networks, values):
        try:
            address = ipaddress.ip_address(value)
        except ValueError:
            fail("TEAGRAM_DEMO_CHARLIE_GATEWAY_ADDRESSES-must-be-ipv4-addresses")
        if address.version != 4:
            fail("TEAGRAM_DEMO_CHARLIE_GATEWAY_ADDRESSES-must-be-ipv4-addresses")
        targets.append((name, str(address), 22))
    return tuple(targets)


def _one_line_command(command: list[str]) -> str:
    try:
        result = subprocess.run(command, check=True, capture_output=True, text=True)
    except subprocess.CalledProcessError as error:
        diagnostic = (error.stderr or "").strip().splitlines()
        detail = f":{diagnostic[0]}" if diagnostic else ""
        fail(f"command-failed:{pathlib.Path(command[0]).name}{detail}")
    except OSError as error:
        fail(f"command-failed:{pathlib.Path(command[0]).name}:{type(error).__name__}")
    return result.stdout.strip()


def lima_probe_container_identity() -> tuple[int, str]:
    container_ids = _one_line_command(
        [
            "docker",
            "ps",
            "--quiet",
            "--filter",
            f"label=com.docker.compose.project={DOCKER_PROJECT}",
            "--filter",
            f"label=com.docker.compose.service={DOCKER_SERVICE}",
        ]
    ).splitlines()
    if len(container_ids) != 1:
        fail("expected-one-running-teagramd-container")
    identity = _one_line_command(
        [
            "docker",
            "inspect",
            "--format",
            '{{.State.Pid}} {{(index .NetworkSettings.Networks "teagram-demo_egress").IPAddress}}',
            container_ids[0],
        ]
    ).split()
    if len(identity) != 2:
        fail("docker-returned-an-invalid-container-network-identity")
    try:
        pid = int(identity[0])
    except ValueError:
        fail("docker-returned-an-invalid-container-pid")
    if pid <= 1 or not pathlib.Path(f"/proc/{pid}/ns/net").exists():
        fail("teagramd-network-namespace-is-not-running")
    try:
        source_ip = ipaddress.ip_address(identity[1])
    except ValueError:
        fail("docker-returned-an-invalid-egress-network-address")
    if source_ip.version != 4:
        fail("docker-returned-an-invalid-egress-network-address")
    return pid, str(source_ip)


def _skip_dns_name(packet: bytes, offset: int) -> int:
    while offset < len(packet):
        length = packet[offset]
        if length & 0xC0 == 0xC0:
            if offset + 1 >= len(packet):
                fail("malformed-dns-name")
            return offset + 2
        offset += 1
        if length == 0:
            return offset
        if length > 63 or offset + length > len(packet):
            fail("malformed-dns-name")
        offset += length
    fail("malformed-dns-name")


def dns_query_a(hostname: str, dns_server: str = DNS_SERVER) -> str:
    query_id = secrets.randbits(16)
    labels = hostname.rstrip(".").encode("ascii").split(b".")
    question = b"".join(bytes((len(label),)) + label for label in labels) + b"\0"
    packet = struct.pack("!HHHHHH", query_id, 0x0100, 1, 0, 0, 0) + question
    packet += struct.pack("!HH", 1, 1)

    try:
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as dns_socket:
            dns_socket.settimeout(5)
            dns_socket.sendto(packet, (dns_server, 53))
            response, _ = dns_socket.recvfrom(4096)
    except OSError as error:
        fail(f"dns-lookup-error:{type(error).__name__}")
    if len(response) < 12:
        fail("dns-response-too-short")
    response_id, flags, question_count, answer_count = struct.unpack("!HHHH", response[:8])
    if response_id != query_id or flags & 0x8000 == 0 or flags & 0x000F != 0:
        fail("dns-lookup-failed")

    offset = 12
    for _ in range(question_count):
        offset = _skip_dns_name(response, offset) + 4
    for _ in range(answer_count):
        offset = _skip_dns_name(response, offset)
        if offset + 10 > len(response):
            fail("malformed-dns-answer")
        record_type, record_class, _, data_length = struct.unpack(
            "!HHIH", response[offset : offset + 10]
        )
        offset += 10
        record = response[offset : offset + data_length]
        if len(record) != data_length:
            fail("malformed-dns-answer")
        offset += data_length
        if record_type == 1 and record_class == 1 and data_length == 4:
            return socket.inet_ntoa(record)
    fail("dns-answer-has-no-ipv4-address")


def public_https_request(hostname: str, address: str) -> None:
    try:
        raw_socket = socket.create_connection((address, 443), timeout=5)
        with ssl.create_default_context().wrap_socket(
            raw_socket, server_hostname=hostname
        ) as connection:
            connection.settimeout(5)
            connection.sendall(
                f"GET / HTTP/1.1\r\nHost: {hostname}\r\nConnection: close\r\n\r\n".encode(
                    "ascii"
                )
            )
            status_line = connection.makefile("rb").readline(4096).decode(
                "ascii", errors="replace"
            )
    except (OSError, ssl.SSLError) as error:
        fail(f"public-https-error:{type(error).__name__}")
    match = re.match(r"^HTTP/\d\.\d ([0-9]{3})(?: |$)", status_line)
    if match is None or not 200 <= int(match.group(1)) < 400:
        fail("public-https-request-failed")


def siteverify_request(address: str) -> None:
    payload = urllib.parse.urlencode(
        {"secret": SITEVERIFY_TEST_SECRET, "response": SITEVERIFY_TEST_TOKEN}
    ).encode("ascii")
    request = (
        f"POST {SITEVERIFY_PATH} HTTP/1.1\r\n"
        f"Host: {SITEVERIFY_HOST}\r\n"
        "Content-Type: application/x-www-form-urlencoded\r\n"
        f"Content-Length: {len(payload)}\r\n"
        "Connection: close\r\n\r\n"
    ).encode("ascii") + payload
    try:
        with socket.create_connection((address, 443), timeout=5) as raw_socket:
            context = ssl.create_default_context()
            with context.wrap_socket(
                raw_socket, server_hostname=SITEVERIFY_HOST
            ) as connection:
                connection.settimeout(5)
                connection.sendall(request)
                with http.client.HTTPResponse(connection) as response:
                    response.begin()
                    if response.status != 200:
                        fail(f"siteverify-http-status:{response.status}")
                    result = json.loads(response.read())
    except (OSError, http.client.HTTPException, json.JSONDecodeError) as error:
        fail(f"siteverify-error:{type(error).__name__}")
    if (
        not isinstance(result, dict)
        or result.get("success") is not True
        or result.get("hostname") != "example.com"
    ):
        fail("siteverify-test-validation-failed")


def probe_lima_inside_network(
    lan_gateway: str,
    host_addresses: tuple[tuple[str, str, int], ...] = (),
    ipv6_enabled: bool = True,
    demo_gateway_targets: tuple[tuple[str, str, int], ...] = (),
    skip_metadata_target: bool = False,
) -> None:
    if not ipv6_enabled:
        host_addresses = tuple(
            target
            for target in host_addresses
            if ipaddress.ip_address(target[1]).version == 4
        )
    targets = (
        TAILNET_PEER,
        *LIMA_BLOCKED_TARGETS,
        ("lima-lan-gateway", lan_gateway, 22),
        *demo_gateway_targets,
        *host_addresses,
    )
    for name, address, port in targets:
        if skip_metadata_target and name == LINK_LOCAL_METADATA_TARGET[0]:
            continue
        probe_target(name, address, port)
    public_address = dns_query_a(PUBLIC_HOST)
    public_https_request(PUBLIC_HOST, public_address)
    siteverify_address = dns_query_a(SITEVERIFY_HOST)
    siteverify_request(siteverify_address)
def probe_charlie_host() -> None:
    for name, address, port in CHARLIE_TARGETS:
        probe_target(name, address, port)
    print("tailnet_isolation_probe=pass tailnet=timeout charlie=timeout router=timeout")


def probe_charlie_inside_network(
    lan_gateway: str,
    host_addresses: tuple[tuple[str, str, int], ...] = (),
    demo_gateway_targets: tuple[tuple[str, str, int], ...] = (),
) -> None:
    targets = (
        *CHARLIE_TARGETS,
        *LIMA_BLOCKED_TARGETS,
        ("charlie-lan-gateway", lan_gateway, 22),
        *demo_gateway_targets,
        *host_addresses,
    )
    seen: set[tuple[str, int]] = set()
    for name, address, port in targets:
        endpoint = (address, port)
        if endpoint in seen:
            continue
        seen.add(endpoint)
        probe_target(name, address, port)
    public_address = dns_query_a(PUBLIC_HOST)
    public_https_request(PUBLIC_HOST, public_address)
    siteverify_address = dns_query_a(SITEVERIFY_HOST)
    siteverify_request(siteverify_address)


def charlie_host_address_targets() -> tuple[tuple[str, str, int], ...]:
    output = _one_line_command(["ip", "-o", "address", "show"])
    targets = host_address_targets_from_ip_output(output)
    if not targets:
        fail("could-not-find-charlie-private-or-tailnet-address")
    return tuple(
        (name.replace("lima-host-", "charlie-host-", 1), address, port)
        for name, address, port in targets
    )


def run_lima_probe_from_host() -> None:
    if os.geteuid() != 0:
        fail("lima-probe-must-run-as-root-to-enter-the-Docker-network-namespace")
    require_host_control_target(*TAILNET_PEER)
    lan_gateway = lima_lan_gateway()
    demo_gateway_targets = lima_demo_gateway_targets()
    for target in demo_gateway_targets:
        require_host_control_target(*target)
    host_targets = lima_host_address_targets()
    ipv6_enabled = lima_demo_ipv6_enabled()
    pid, source_ip = lima_probe_container_identity()
    script_path = pathlib.Path(__file__).resolve()
    environment = os.environ.copy()
    environment["TEAGRAM_DEMO_LAN_GATEWAY"] = lan_gateway
    environment["TEAGRAM_DEMO_HOST_ADDRESSES"] = " ".join(
        address for _, address, _ in host_targets
    )
    environment["TEAGRAM_DEMO_GATEWAY_ADDRESSES"] = " ".join(
        address for _, address, _ in demo_gateway_targets
    )
    environment["TEAGRAM_DEMO_IPV6_ENABLED"] = str(ipv6_enabled).lower()
    environment["TEAGRAM_DEMO_SKIP_METADATA_PROBE"] = "true"
    try:
        result = subprocess.run(
            [
                "nsenter",
                "--target",
                str(pid),
                "--net",
                "--",
                sys.executable,
                str(script_path),
                "--inside",
            ],
            check=False,
            env=environment,
        )
    except OSError as error:
        fail(f"could-not-enter-demo-network-namespace:{type(error).__name__}")
    if result.returncode != 0:
        raise SystemExit(result.returncode)
    verify_lima_link_local_drop(pid, source_ip, script_path, environment)
    verify_lima_multicast_drop(pid, source_ip, script_path, environment)
    print(
        "tailnet_isolation_probe=pass tailnet=timeout lan_gateway=timeout "
        "private_ranges=timeout demo_gateways=timeout lima_addresses=timeout "
        "link_local=egress_drop multicast=input_drop "
        "egress_multicast_policy=installed dns=pass https=pass siteverify=pass"
    )


def run_charlie_probe_from_host() -> None:
    if os.geteuid() != 0:
        fail("charlie-probe-must-run-as-root-to-enter-the-Docker-network-namespace")
    for target in CHARLIE_TARGETS:
        require_host_control_target(*target)
    lan_gateway = charlie_lan_gateway()
    demo_gateway_targets = charlie_demo_gateway_targets()
    for target in demo_gateway_targets:
        require_host_control_target(*target)
    host_targets = charlie_host_address_targets()
    if charlie_demo_ipv6_enabled():
        fail("charlie-demo-egress-network-must-have-IPv6-disabled")
    pid, source_ip = charlie_probe_container_identity()
    script_path = pathlib.Path(__file__).resolve()
    environment = os.environ.copy()
    environment["TEAGRAM_DEMO_CHARLIE_LAN_GATEWAY"] = lan_gateway
    environment["TEAGRAM_DEMO_CHARLIE_HOST_ADDRESSES"] = " ".join(
        address for _, address, _ in host_targets
    )
    environment["TEAGRAM_DEMO_CHARLIE_GATEWAY_ADDRESSES"] = " ".join(
        address for _, address, _ in demo_gateway_targets
    )
    try:
        result = subprocess.run(
            [
                "nsenter",
                "--target",
                str(pid),
                "--net",
                "--",
                sys.executable,
                str(script_path),
                "--charlie-inside",
            ],
            check=False,
            env=environment,
        )
    except OSError as error:
        fail(f"could-not-enter-charlie-demo-network-namespace:{type(error).__name__}")
    if result.returncode != 0:
        raise SystemExit(result.returncode)
    print(
        f"tailnet_isolation_probe=pass egress_source={source_ip} "
        "tailnet=timeout private_ranges=timeout demo_gateways=timeout "
        "charlie_addresses=timeout dns=pass https=pass siteverify=pass"
    )


def verify_lima_link_local_drop(
    pid: int, source_ip: str, script_path: pathlib.Path, environment: dict[str, str]
) -> None:
    source_port = secrets.randbelow(65535 - 32768 + 1) + 32768
    nonce = secrets.token_hex(8)
    comment = f"teagram-probe-metadata-{nonce}"
    descriptor = lima_firewall_lock_acquire()
    try:
        probe_rule = [
            "iptables",
            "-w",
            "10",
            "-t",
            "filter",
            "-I",
            EGRESS_DROP_CHAIN,
            str(lima_link_local_drop_rule_position()),
            "-s",
            f"{source_ip}/32",
            "-d",
            f"{LINK_LOCAL_METADATA_TARGET[1]}/32",
            "-p",
            "tcp",
            "--sport",
            str(source_port),
            "--dport",
            str(LINK_LOCAL_METADATA_TARGET[2]),
            "-m",
            "comment",
            "--comment",
            comment,
            "-j",
            "LOG",
            "--log-prefix",
            f"metadata-{nonce}",
        ]
        insertion_attempted = False
        try:
            _one_line_command(probe_rule)
            insertion_attempted = True
            packets_before = lima_link_local_probe_packet_count(
                source_ip, source_port, comment
            )
            if packets_before != 0:
                fail("new-link-local-probe-rule-has-a-nonzero-counter")
            probe_environment = environment.copy()
            probe_environment["TEAGRAM_DEMO_METADATA_PROBE_SOURCE_IP"] = source_ip
            probe_environment["TEAGRAM_DEMO_METADATA_PROBE_SOURCE_PORT"] = str(source_port)
            try:
                result = subprocess.run(
                    [
                        "nsenter",
                        "--target",
                        str(pid),
                        "--net",
                        "--",
                        sys.executable,
                        str(script_path),
                        "--metadata-only",
                    ],
                    check=False,
                    env=probe_environment,
                )
            except OSError as error:
                fail(f"could-not-enter-demo-network-namespace:{type(error).__name__}")
            if result.returncode != 0:
                raise SystemExit(result.returncode)
            packets_after = lima_link_local_probe_packet_count(
                source_ip, source_port, comment
            )
            if packets_after <= packets_before:
                fail("link-local-probe-did-not-hit-egress-firewall-drop")
        finally:
            if insertion_attempted:
                _one_line_command(
                    [*probe_rule[:5], "-D", probe_rule[6], *probe_rule[8:]]
                )
    finally:
        lima_firewall_lock_release(descriptor)


def verify_lima_multicast_drop(
    pid: int, source_ip: str, script_path: pathlib.Path, environment: dict[str, str]
) -> None:
    multicast_port = secrets.randbelow(65535 - 32768 + 1) + 32768
    multicast_nonce = secrets.token_hex(8)
    multicast_comment = f"teagram-probe-{multicast_nonce}"
    descriptor = lima_firewall_lock_acquire()
    try:
        # Lima delivers 224.0.0.1 to INPUT, so also validate the separate
        # forwarding-chain policy that this packet does not traverse.
        lima_egress_multicast_drop_rule_position()
        multicast_rule = [
            "iptables",
            "-w",
            "10",
            "-t",
            "filter",
            "-I",
            MULTICAST_DROP_CHAIN,
            str(lima_multicast_drop_rule_position()),
            "-s",
            f"{source_ip}/32",
            "-d",
            MULTICAST_DROP_CIDR,
            "-p",
            "udp",
            "--dport",
            str(multicast_port),
            "-m",
            "comment",
            "--comment",
            multicast_comment,
            "-j",
            "LOG",
            "--log-prefix",
            f"probe-{multicast_nonce}",
        ]
        insertion_attempted = False
        try:
            _one_line_command(multicast_rule)
            insertion_attempted = True
            multicast_packets_before = lima_multicast_probe_packet_count(
                source_ip, multicast_port, multicast_comment
            )
            if multicast_packets_before != 0:
                fail("new-multicast-probe-rule-has-a-nonzero-counter")
            probe_environment = environment.copy()
            probe_environment["TEAGRAM_DEMO_MULTICAST_PROBE_PORT"] = str(multicast_port)
            try:
                result = subprocess.run(
                    [
                        "nsenter",
                        "--target",
                        str(pid),
                        "--net",
                        "--",
                        sys.executable,
                        str(script_path),
                        "--multicast-only",
                    ],
                    check=False,
                    env=probe_environment,
                )
            except OSError as error:
                fail(f"could-not-enter-demo-network-namespace:{type(error).__name__}")
            if result.returncode != 0:
                raise SystemExit(result.returncode)
            multicast_packets_after = lima_multicast_probe_packet_count(
                source_ip, multicast_port, multicast_comment
            )
            if multicast_packets_after != multicast_packets_before + 1:
                fail("multicast-probe-datagram-did-not-hit-host-input-firewall")
        finally:
            if insertion_attempted:
                _one_line_command(
                    [
                        *multicast_rule[:5],
                        "-D",
                        multicast_rule[6],
                        *multicast_rule[8:],
                    ]
                )
    finally:
        lima_firewall_lock_release(descriptor)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument(
        "--charlie",
        action="store_true",
        help="check public and blocked egress from the running charlie demo server",
    )
    mode.add_argument(
        "--charlie-inside",
        action="store_true",
        help=argparse.SUPPRESS,
    )
    mode.add_argument(
        "--inside",
        action="store_true",
        help=argparse.SUPPRESS,
    )
    mode.add_argument(
        "--multicast-only",
        action="store_true",
        help=argparse.SUPPRESS,
    )
    mode.add_argument(
        "--metadata-only",
        action="store_true",
        help=argparse.SUPPRESS,
    )
    args = parser.parse_args()

    if args.charlie:
        run_charlie_probe_from_host()
    elif args.charlie_inside:
        gateway = os.environ.get("TEAGRAM_DEMO_CHARLIE_LAN_GATEWAY", "")
        try:
            parsed_gateway = ipaddress.ip_address(gateway)
        except ValueError:
            fail("TEAGRAM_DEMO_CHARLIE_LAN_GATEWAY-must-be-an-IPv4-address")
        if parsed_gateway.version != 4 or not any(
            parsed_gateway in network for network in LIMA_LAN_CIDRS
        ):
            fail("TEAGRAM_DEMO_CHARLIE_LAN_GATEWAY-must-be-in-a-blocked-private-range")
        host_addresses = os.environ.get("TEAGRAM_DEMO_CHARLIE_HOST_ADDRESSES", "").split()
        if not host_addresses:
            fail("TEAGRAM_DEMO_CHARLIE_HOST_ADDRESSES-must-include-private-or-tailnet-addresses")
        demo_gateway_targets = charlie_demo_gateway_targets_from_addresses(
            os.environ.get("TEAGRAM_DEMO_CHARLIE_GATEWAY_ADDRESSES", "")
        )
        host_targets = []
        for index, value in enumerate(host_addresses, start=1):
            try:
                address = ipaddress.ip_address(value)
            except ValueError:
                fail("TEAGRAM_DEMO_CHARLIE_HOST_ADDRESSES-must-be-IP-addresses")
            if address.version == 6 and not any(address in network for network in BLOCKED_IPV6_CIDRS):
                continue
            if address.version == 4 and not any(address in network for network in LIMA_LAN_CIDRS):
                continue
            host_targets.append((f"charlie-host-{index}", str(address), 22))
        if not host_targets:
            fail("TEAGRAM_DEMO_CHARLIE_HOST_ADDRESSES-must-include-private-or-tailnet-addresses")
        probe_charlie_inside_network(
            str(parsed_gateway),
            tuple(host_targets),
            demo_gateway_targets,
        )
    elif args.multicast_only:
        multicast_port = os.environ.get("TEAGRAM_DEMO_MULTICAST_PROBE_PORT", "")
        try:
            parsed_multicast_port = int(multicast_port)
        except ValueError:
            fail("TEAGRAM_DEMO_MULTICAST_PROBE_PORT-must-be-a-port-number")
        if not 1 <= parsed_multicast_port <= 65535:
            fail("TEAGRAM_DEMO_MULTICAST_PROBE_PORT-must-be-a-port-number")
        probe_multicast_target(
            LIMA_BLOCKED_MULTICAST[0], LIMA_BLOCKED_MULTICAST[1], parsed_multicast_port
        )
    elif args.metadata_only:
        source_ip = os.environ.get("TEAGRAM_DEMO_METADATA_PROBE_SOURCE_IP", "")
        try:
            parsed_source = ipaddress.ip_address(source_ip)
        except ValueError:
            fail("TEAGRAM_DEMO_METADATA_PROBE_SOURCE_IP-must-be-an-IPv4-address")
        if parsed_source.version != 4:
            fail("TEAGRAM_DEMO_METADATA_PROBE_SOURCE_IP-must-be-an-IPv4-address")
        source_port = os.environ.get("TEAGRAM_DEMO_METADATA_PROBE_SOURCE_PORT", "")
        try:
            parsed_source_port = int(source_port)
        except ValueError:
            fail("TEAGRAM_DEMO_METADATA_PROBE_SOURCE_PORT-must-be-a-port-number")
        if not 1 <= parsed_source_port <= 65535:
            fail("TEAGRAM_DEMO_METADATA_PROBE_SOURCE_PORT-must-be-a-port-number")
        probe_target(
            LINK_LOCAL_METADATA_TARGET[0],
            LINK_LOCAL_METADATA_TARGET[1],
            LINK_LOCAL_METADATA_TARGET[2],
            source_address=(str(parsed_source), parsed_source_port),
        )
    elif args.inside:
        gateway = os.environ.get("TEAGRAM_DEMO_LAN_GATEWAY", "")
        try:
            parsed_gateway = ipaddress.ip_address(gateway)
        except ValueError:
            fail("TEAGRAM_DEMO_LAN_GATEWAY-must-be-an-IPv4-address")
        if parsed_gateway.version != 4 or not any(
            parsed_gateway in network for network in LIMA_LAN_CIDRS
        ):
            fail("TEAGRAM_DEMO_LAN_GATEWAY-must-be-in-a-blocked-private-range")
        addresses = os.environ.get("TEAGRAM_DEMO_HOST_ADDRESSES", "").split()
        if not addresses:
            fail("TEAGRAM_DEMO_HOST_ADDRESSES-must-include-Lima-private-or-tailnet-addresses")
        ipv6_enabled = os.environ.get("TEAGRAM_DEMO_IPV6_ENABLED", "")
        if ipv6_enabled not in ("true", "false"):
            fail("TEAGRAM_DEMO_IPV6_ENABLED-must-be-true-or-false")
        host_targets = tuple(
            (f"lima-host-{index}", address, 22)
            for index, address in enumerate(addresses, start=1)
        )
        demo_gateway_targets = lima_demo_gateway_targets_from_addresses(
            os.environ.get("TEAGRAM_DEMO_GATEWAY_ADDRESSES", "")
        )
        probe_lima_inside_network(
            str(parsed_gateway),
            host_targets,
            ipv6_enabled=ipv6_enabled == "true",
            demo_gateway_targets=demo_gateway_targets,
            skip_metadata_target=(
                os.environ.get("TEAGRAM_DEMO_SKIP_METADATA_PROBE", "false") == "true"
            ),
        )
    else:
        run_lima_probe_from_host()


if __name__ == "__main__":
    main()
