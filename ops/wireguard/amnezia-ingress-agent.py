#!/usr/bin/env python3
"""Converge API-owned peers on the native AmneziaWG ingress."""

import base64
from datetime import datetime, timezone
import http.client
import ipaddress
import json
import os
from pathlib import Path
import re
import subprocess
import sys
from tempfile import TemporaryDirectory
from urllib.parse import urlsplit
from uuid import UUID


INTERFACE = "awg-users"
CONFIG = Path("/etc/amnezia/amneziawg/awg-users.conf")
POOL = ipaddress.IPv4Network("10.90.0.128/25")
RESOLVER = "10.90.0.1"
ROUTING_STATE = Path("/var/lib/my-utils-wireguard/geo-routing-status.json")
EXIT_STATE = Path("/var/lib/my-utils-wireguard/exit-health.json")
EXIT_INTERFACES = {"awg-exit", "awg-exit-b"}


class AgentError(Exception):
    pass


def command(*args, output=subprocess.PIPE):
    try:
        return subprocess.run(
            args, check=True, stdout=output, stderr=subprocess.DEVNULL, text=True, timeout=5
        ).stdout
    except (OSError, subprocess.SubprocessError) as error:
        # awg can quote offending configuration lines in stderr, including keys.
        raise AgentError(f"{args[0]} {args[1]} failed") from error


def api_request(base, relay_id, token, resource, body=None):
    connection_type = {"http": http.client.HTTPConnection, "https": http.client.HTTPSConnection}
    connection = connection_type[base.scheme](base.hostname, base.port, timeout=8)
    route = f"{base.path.rstrip('/')}/api/internal/wireguard/relays/{relay_id}/{resource}"
    headers = {"X-WireGuard-Agent-Token": token}
    try:
        if body is None:
            connection.request("GET", route, headers=headers)
            response = connection.getresponse()
            if response.status != 200:
                raise AgentError(f"Agent desired request returned HTTP {response.status}")
            maximum_bytes = 64 * 1024
            data = response.read(maximum_bytes + 1)
            if len(data) > maximum_bytes:
                raise AgentError("Agent desired response is too large")
            return json.loads(data)

        headers["Content-Type"] = "application/json"
        connection.request("POST", route, body=json.dumps(body).encode(), headers=headers)
        response = connection.getresponse()
        if response.status != 204:
            raise AgentError(f"Agent heartbeat returned HTTP {response.status}")
    except (OSError, http.client.HTTPException, ValueError) as error:
        raise AgentError(f"Agent {resource} request failed") from error
    finally:
        connection.close()


def valid_public_key(key):
    if not isinstance(key, str) or not re.fullmatch(r"[A-Za-z0-9+/]{43}=", key):
        return False
    decoded = base64.b64decode(key, validate=True)
    return any(decoded) and base64.b64encode(decoded).decode() == key


def desired_peers(desired, server_key):
    if (not isinstance(desired, dict) or desired.get("interfaceName") != INTERFACE
            or type(desired.get("revision")) is not int or not 0 <= desired["revision"] < 2**63
            or not isinstance(desired.get("peers"), list) or len(desired["peers"]) > POOL.num_addresses):
        raise AgentError("Invalid AWG desired state")

    peers = {}
    addresses = set()
    for peer in desired["peers"]:
        try:
            key = peer["publicKey"]
            allowed = ipaddress.IPv4Network(peer["allowedIp"])
        except (KeyError, TypeError, ValueError) as error:
            raise AgentError("Invalid AWG desired peer") from error
        if not valid_public_key(key) or key == server_key or key in peers:
            raise AgentError("Invalid or duplicate AWG desired public key")
        address = allowed.network_address
        if (allowed.prefixlen != 32 or str(allowed) != peer["allowedIp"]
                or not POOL.network_address < address < POOL.broadcast_address or address in addresses):
            raise AgentError("AWG desired peer address is outside the managed host pool or duplicate")
        peers[key] = allowed
        addresses.add(address)
    return peers


def config_entries(lines):
    for raw in lines:
        # Match awg's whitespace handling for the peer fields inspected here.
        line = "".join(raw.partition("#")[0].split())
        if line.startswith("["):
            yield line.lower(), ""
        else:
            name, separator, value = line.partition("=")
            if separator:
                yield name.lower(), value


def check_static_peers(config, peers):
    in_peer = False
    keys = set()
    for name, value in config_entries(config):
        if name.startswith("["):
            in_peer = name == "[peer]"
        elif in_peer and name == "publickey":
            if value in peers:
                raise AgentError("AWG desired public key conflicts with a static peer")
            keys.add(value)
        elif in_peer and name == "allowedips":
            for entry in value.split(","):
                if not entry:
                    continue
                try:
                    subnet = ipaddress.ip_network(entry, strict=False)
                except ValueError as error:
                    raise AgentError("Invalid AllowedIPs in static AWG configuration") from error
                if any(peer.network_address in subnet for peer in peers.values()):
                    raise AgentError("AWG desired address conflicts with a static peer")
    return keys


def sync_peers(peers):
    with CONFIG.open() as config:
        metadata = os.fstat(config.fileno())
        if metadata.st_uid != os.geteuid() or metadata.st_mode & 0o077:
            raise AgentError("AWG base configuration must be owner-only")
        if any(name == "saveconfig" and value.lower() == "true" for name, value in config_entries(config)):
            raise AgentError("AWG base configuration must keep SaveConfig disabled")

    with TemporaryDirectory(dir=os.environ.get("RUNTIME_DIRECTORY"), prefix="sync-") as temporary:
        path = Path(temporary) / "sync.conf"
        with path.open("w+") as config:
            command("awg-quick", "strip", str(CONFIG), output=config)
            config.seek(0)
            static_keys = check_static_peers(config, peers)
            config.seek(0, os.SEEK_END)
            for key, allowed in peers.items():
                config.write(f"\n[Peer]\nPublicKey = {key}\nAllowedIPs = {allowed}\n")
        command("awg", "syncconf", INTERFACE, str(path))
    return static_keys


def peer_counters(peers, static_keys):
    counters = {}
    seen_static = set()
    # Keep only the public key and native statistics from each managed peer row.
    for row in command("awg", "show", INTERFACE, "dump").splitlines()[1:]:
        fields = row.split("\t")
        key = fields[0]
        if key not in peers:
            seen_static.add(key)
            continue
        try:
            handshake, received, sent = (int(value) for value in fields[4:7])
            if fields[3] != str(peers[key]) or min(handshake, received, sent) < 0:
                raise ValueError()
        except (IndexError, ValueError) as error:
            raise AgentError("Invalid AWG managed peer read-back") from error
        counters[key] = {"publicKey": key, "latestHandshakeEpochSeconds": handshake,
                         "receiveBytes": received, "transmitBytes": sent}
    if counters.keys() != peers.keys() or seen_static != static_keys:
        raise AgentError("Applied AWG peers do not match static and desired peers")
    return list(counters.values())


def routing_healthy(mode, active_exit_interface):
    try:
        rules = command("ip", "-4", "rule", "show")
        routes = json.loads(command("ip", "-j", "-4", "route", "show", "table", "51889"))
        defaults = [route for route in routes if route.get("dst") == "default"]
        if not re.search(r"^1090:\s+from 10\.90\.0\.0/24 iif awg-users lookup 51889 proto 243$", rules, re.M):
            return False
        if not any(route.get("type") == "unreachable" for route in defaults):
            return False
        if any(route.get("type") != "unreachable" and route.get("dev") not in EXIT_INTERFACES
               for route in defaults):
            return False
        if active_exit_interface and not any(route.get("dev") == active_exit_interface for route in defaults):
            return False
        if mode == "RU_DIRECT_AWG_DEFAULT":
            geo = command("nft", "--terse", "list", "chain", "ip", "myutils_wg_geo", "prerouting")
            if ('comment "myutils-awg-users-ru"' not in geo
                    or not re.search(r"^1088:\s+from all fwmark 0x51890 lookup main$", rules, re.M)):
                return False
        firewall = command("nft", "--terse", "list", "table", "inet", "myutils_awg_users")
        if 'iifname "awg-users" ip saddr 10.90.0.0/24' not in firewall or f"dnat ip to {RESOLVER}" not in firewall:
            return False
        command("systemctl", "is-active", "--quiet", "my-utils-awg-users-dns.service")
        answers = command("dig", "+time=2", "+tries=1", "+short", f"@{RESOLVER}", "example.com", "A")
        return any(re.fullmatch(r"(?:[0-9]{1,3}\.){3}[0-9]{1,3}", line) for line in answers.splitlines())
    except (AgentError, ValueError):
        return False


def status_file(path):
    try:
        status = json.loads(path.read_text())
        if isinstance(status, dict):
            return status
    except (OSError, ValueError):
        pass
    return {}


def add_health(heartbeat):
    # The independent failover worker remains the source of shared exit health.
    exits = status_file(EXIT_STATE)
    if (exits.get("schemaVersion") == 1 and exits.get("overallStatus") in ("HEALTHY", "DEGRADED", "DOWN")
            and isinstance(exits.get("exits"), dict) and isinstance(exits.get("counters"), dict)):
        heartbeat["exitHealth"] = exits

    routing = status_file(ROUTING_STATE)
    mode, count, updated = (routing.get(key) for key in ("mode", "ruPrefixCount", "updatedAt"))
    if (type(count) is int and isinstance(updated, str)
            and ((mode == "AWG_ONLY" and count == 0) or (mode == "RU_DIRECT_AWG_DEFAULT" and 0 < count <= 100000))):
        heartbeat["routingStatus"] = {
            "mode": mode, "ruPrefixCount": count, "updatedAt": updated,
            "checkedAt": datetime.now(timezone.utc).isoformat(timespec="seconds"),
            "healthy": routing_healthy(mode, exits.get("activeInterface")),
        }


def main():
    os.umask(0o077)
    try:
        base = urlsplit(os.environ["WIREGUARD_API_BASE_URL"])
        relay_id = UUID(os.environ["WIREGUARD_RELAY_ID"])
        token = os.environ.pop("WIREGUARD_AGENT_TOKEN")
        endpoint = os.environ["WIREGUARD_PUBLIC_ENDPOINT"]
    except (KeyError, ValueError) as error:
        raise AgentError("Required AWG agent setting is missing or invalid") from error
    if (base.scheme not in {"http", "https"} or not base.hostname or base.username is not None
            or base.query or base.fragment or not re.fullmatch(r"[A-Za-z0-9_-]{43}", token) or not endpoint):
        raise AgentError("AWG agent settings are invalid")

    desired = api_request(base, relay_id, token, "desired")
    server_key = command("awg", "show", INTERFACE, "public-key").strip()
    if not valid_public_key(server_key):
        raise AgentError("AWG interface has no usable public key")
    peers = desired_peers(desired, server_key)
    static_keys = sync_peers(peers)

    heartbeat = {"serverPublicKey": server_key, "publicEndpoint": endpoint,
                 "appliedRevision": desired["revision"], "peers": peer_counters(peers, static_keys)}
    add_health(heartbeat)
    api_request(base, relay_id, token, "heartbeat", heartbeat)


if __name__ == "__main__":
    try:
        main()
    except AgentError as error:
        sys.exit(f"AmneziaWG ingress agent: {error}")
    except (OSError, ValueError):
        sys.exit("AmneziaWG ingress agent: invalid or unavailable local configuration")
