#!/usr/bin/env python3
"""Read cumulative route counters once. Only reconcile changed /32s in our own chain."""

from collections import defaultdict
import hashlib
import ipaddress
import json
from pathlib import Path
import re
import shlex
import subprocess
import sys

FIELDS = {
    "ru-upload": "ruUploadBytes",
    "non-ru-upload": "nonRuUploadBytes",
    "ru-download": "ruDownloadBytes",
    "non-ru-download": "nonRuDownloadBytes",
}
MARKER = re.compile(r"myutils:([0-9.]+):(ru-upload|non-ru-upload|ru-download|non-ru-download)(?::([a-f0-9]{24}))?")


def peer_rules(ip, owner, ingress, direct, external, mark):
    # Marked upload must be matched before the unmarked catch-all.
    matches = (
        f"-s {ip}/32 -i {ingress} -m mark --mark {mark}",
        f"-s {ip}/32 -i {ingress}",
        f"-d {ip}/32 -i {direct} -o {ingress}",
        f"-d {ip}/32 -i {external} -o {ingress}",
    )
    return [f"{match} -m comment --comment myutils:{ip}:{kind}:{owner} -j RETURN"
            for kind, match in zip(FIELDS, matches)]


def inventory(snapshot, chain):
    groups = defaultdict(list)
    if "*mangle" not in snapshot.splitlines() or "COMMIT" not in snapshot.splitlines():
        raise ValueError("Incomplete mangle snapshot")
    exists = False
    jumps = 0
    for line in snapshot.splitlines():
        if line.startswith(f":{chain} "):
            if not line.startswith(f":{chain} - "):
                raise ValueError("Refusing to manage a built-in chain")
            exists = True
        if not line.startswith("["):
            continue
        count, _, rule = line.partition(" ")
        if rule == f"-A FORWARD -j {chain}":
            jumps += 1
        if not rule.startswith(f"-A {chain} "):
            continue
        parts = shlex.split(rule)[2:]
        marker = MARKER.fullmatch(parts[-3]) if len(parts) >= 6 else None
        if (not marker or parts[-6:-3] != ["-m", "comment", "--comment"]
                or parts[-2:] != ["-j", "RETURN"]
                or not all(re.fullmatch(r"[a-zA-Z0-9_=+.:/-]+", word) for word in parts)):
            raise ValueError("Unrecognized rule in the dedicated traffic chain")
        ip, kind, owner = marker.groups()
        if not re.fullmatch(r"\[[0-9]+:[0-9]+\]", count):
            raise ValueError("Missing rule counters")
        groups[ip].append((" ".join(parts), kind, owner, count))
    if jumps > 1:
        raise ValueError("Duplicate traffic chain jump")
    return exists, jumps, groups


def plan(snapshot, peers, chain, ingress, direct, external, mark):
    if (not re.fullmatch(r"[a-zA-Z0-9_-]{1,28}", chain)
            or not all(re.fullmatch(r"[a-zA-Z0-9_=+.-]{1,15}", x) for x in (ingress, direct, external))
            or not re.fullmatch(r"0x[0-9a-fA-F]{1,8}", mark)):
        raise ValueError("Invalid traffic configuration")
    exists, jumps, groups = inventory(snapshot, chain)
    changes = []
    if not exists:
        changes.append(f":{chain} - [0:0]")
    if not jumps:
        changes.append(f"-I FORWARD 1 -j {chain}")
    result = {}
    wanted = {}
    for peer in peers:
        addr = ipaddress.IPv4Interface(peer["allowedIp"])
        ip, key = str(addr.ip), peer["publicKey"]
        if addr.network.prefixlen != 32 or ip in wanted or key in result:
            raise ValueError("Expected unique peer keys and IPv4 hosts")
        owner = hashlib.sha256(key.encode()).hexdigest()[:24]
        wanted[ip] = (key, owner, peer_rules(ip, owner, ingress, direct, external, hex(int(mark, 16))))
        result[key] = dict.fromkeys(FIELDS.values(), 0)
    for ip in sorted(groups.keys() | wanted.keys()):
        old = groups[ip]
        key, owner, rules = wanted.get(ip, (None, None, []))
        saved = {}
        for rule, kind, tag, count in old:
            # Old IP-only rules cannot prove ownership (including retries after
            # syncconf), so start a fresh baseline once, as on address reuse.
            if key and tag == owner:
                if kind in saved:
                    raise ValueError("Duplicate traffic counter for peer")
                saved[kind] = count
                result[key][FIELDS[kind]] = int(count.split(":")[1][:-1])
        if [row[0] for row in old] == rules:
            continue
        changes.extend(f"-D {chain} {rule}" for rule, *_ in old)
        for kind, rule in zip(FIELDS, rules):
            changes.append(f"{saved.get(kind, '[0:0]')} -A {chain} {rule}")
    return result, changes


def main():
    desired, *options = sys.argv[1:]
    peers = json.loads(Path(desired).read_bytes())["peers"]
    snapshot = subprocess.run(["iptables-save", "-c", "-t", "mangle"], text=True,
                              stdout=subprocess.PIPE, check=True, timeout=10).stdout
    counters, changes = plan(snapshot, peers, *options)
    if changes:
        payload = "\n".join(["*mangle", *changes, "COMMIT", ""])
        subprocess.run(["iptables-restore", "-w", "5", "--noflush", "--counters"],
                       input=payload, text=True, check=True, timeout=15)
        print(f"WireGuard accounting reconciled: {len(changes)} changes", file=sys.stderr)
    json.dump(counters, sys.stdout)


if __name__ == "__main__":
    main()
