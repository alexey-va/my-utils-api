#!/usr/bin/env python3
"""Exercise the ingress agent with a protected fixture and simulated host commands."""

import base64
import importlib.util
import json
import os
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import Mock, patch


spec = importlib.util.spec_from_file_location("agent", Path(__file__).parents[1] / "amnezia-ingress-agent.py")
agent = importlib.util.module_from_spec(spec)
spec.loader.exec_module(agent)


def key(value):
    return base64.b64encode(bytes([value]) * 32).decode()


SERVER_KEY, STATIC_KEY, MANAGED_KEY = (key(value) for value in (1, 2, 3))
MANAGED = {"publicKey": MANAGED_KEY, "allowedIp": "10.90.0.130/32"}
BASE_CONFIG = (
    f"[Interface]\nPrivateKey = {key(4)}\nListenPort = 51821\nS3 = 36\nH1 = 81-90\n"
    f"[Peer]\nPublicKey = {STATIC_KEY}\nPresharedKey = {key(5)}\nAllowedIPs = 10.90.0.2/32\n"
)


class AgentTest(unittest.TestCase):
    def setUp(self):
        temporary = TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.base = self.root / "awg-users.conf"
        self.base.write_text(BASE_CONFIG)
        self.base.chmod(0o600)
        self.route_status = self.root / "geo-routing-status.json"
        self.route_status.write_text(json.dumps({
            "mode": "RU_DIRECT_AWG_DEFAULT", "ruPrefixCount": 8664, "updatedAt": "2026-12-03T07:15:07Z",
        }))
        self.synced = []
        self.want = {
            "revision": 9, "interfaceName": "awg-users", "exitPreference": "SECONDARY", "peers": [MANAGED],
        }
        self.live = [MANAGED]
        self.policy_rule = "1090:\tfrom 10.90.0.0/24 iif awg-users lookup 51889 proto 243\n"
        self.dns_answer = "1.1.1.1\n"

    def command(self, *args, output=None):
        if args == ("awg-quick", "strip", str(self.base)):
            output.write(self.base.read_text())
            return None
        if args[:3] == ("awg", "syncconf", "awg-users"):
            path = Path(args[3])
            self.assertEqual(path.parent.stat().st_mode & 0o777, 0o700)
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
            self.synced.append((path, path.read_text()))
            return ""
        if args == ("awg", "show", "awg-users", "public-key"):
            return SERVER_KEY + "\n"
        if args == ("awg", "show", "awg-users", "dump"):
            peers = [{"publicKey": STATIC_KEY, "allowedIp": "10.90.0.2/32"}, *self.live]
            rows = [f"{peer['publicKey']}\tPSK\t(none)\t{peer['allowedIp']}\t72\t98\t123\t0" for peer in peers]
            return "PRIVATE-KEY\tPUBLIC-KEY\t51821\n" + "\n".join(rows) + "\n"
        if args == ("ip", "-4", "rule", "show"):
            return self.policy_rule + "1088:\tfrom all fwmark 0x51890 lookup main\n"
        if args == ("ip", "-j", "-4", "route", "show", "table", "51889"):
            return '[{"dst":"default","dev":"awg-exit"},{"dst":"default","type":"unreachable"}]'
        if args == ("nft", "--terse", "list", "chain", "ip", "myutils_wg_geo", "prerouting"):
            return 'comment "myutils-awg-users-ru"'
        if args == ("nft", "--terse", "list", "table", "inet", "myutils_awg_users"):
            return 'iifname "awg-users" ip saddr 10.90.0.0/24 dnat ip to 10.90.0.1'
        if args == ("systemctl", "is-active", "--quiet", "my-utils-awg-users-dns.service"):
            return ""
        if args == ("dig", "+time=2", "+tries=1", "+short", "@10.90.0.1", "example.com", "A"):
            return self.dns_answer
        self.fail(f"Unexpected command {args[0]} {args[1]}")

    def run_agent(self):
        relay = "b7a5a687-fbfa-48e1-b2a5-948c4eec5d35"
        token = "x" * 43
        env = {"WIREGUARD_API_BASE_URL": "http://127.0.0.1:8080", "WIREGUARD_RELAY_ID": relay,
               "WIREGUARD_AGENT_TOKEN": token, "WIREGUARD_PUBLIC_ENDPOINT": "vpn.example.test:51821",
               "RUNTIME_DIRECTORY": str(self.root)}
        conn = Mock()
        conn.getresponse.side_effect = [Mock(status=200, read=Mock(return_value=json.dumps(self.want).encode())),
                                        Mock(status=204)]
        with patch.dict(os.environ, env), patch.multiple(
            agent, CONFIG=self.base, ROUTING_STATE=self.route_status, EXIT_STATE=self.root / "exit-health.json",
            command=self.command,
        ), patch.object(agent.http.client, "HTTPConnection", return_value=conn):
            agent.main()
        get, post = conn.request.call_args_list
        route = f"/api/internal/wireguard/relays/{relay}"
        self.assertEqual(get.args, ("GET", route + "/desired"))
        self.assertEqual(post.args, ("POST", route + "/heartbeat"))
        for request in (get, post):
            self.assertEqual(request.kwargs["headers"]["X-WireGuard-Agent-Token"], token)
        return json.loads(post.kwargs["body"])

    def test_apply_and_disable_keep_static_peer_and_report_native_totals(self):
        heartbeat = self.run_agent()
        path, config = self.synced[-1]
        self.assertFalse(path.exists())
        self.assertEqual(config, BASE_CONFIG + f"\n[Peer]\nPublicKey = {MANAGED_KEY}\nAllowedIPs = 10.90.0.130/32\n")
        self.assertEqual(heartbeat["appliedRevision"], 9)
        self.assertEqual(heartbeat["peers"], [{"publicKey": MANAGED_KEY, "latestHandshakeEpochSeconds": 72,
                                              "receiveBytes": 98, "transmitBytes": 123}])
        self.assertTrue(heartbeat["routingStatus"]["healthy"])

        self.live = self.want["peers"] = []
        self.want["revision"] = 10
        self.policy_rule = ""
        heartbeat = self.run_agent()
        self.assertEqual(self.synced[-1][1], BASE_CONFIG)
        self.assertEqual(self.base.read_text(), BASE_CONFIG)
        self.assertEqual(heartbeat["appliedRevision"], 10)
        self.assertEqual(heartbeat["peers"], [])
        self.assertFalse(heartbeat["routingStatus"]["healthy"])
        self.policy_rule = "1090:\tfrom 10.90.0.0/24 iif awg-users lookup 51889 proto 243\n"
        self.dns_answer = ""
        self.assertFalse(self.run_agent()["routingStatus"]["healthy"])

    def test_rejects_bad_desired_and_static_conflicts_before_sync(self):
        for desired, base, error in (
            ([dict(MANAGED, allowedIp="10.90.0.2/32")], BASE_CONFIG, "outside the managed host pool"),
            ([dict(MANAGED, allowedIp="10.90.0.128/32")], BASE_CONFIG, "outside the managed host pool"),
            ([MANAGED, dict(MANAGED, publicKey=key(6))], BASE_CONFIG, "or duplicate"),
            ([dict(MANAGED, publicKey=STATIC_KEY)], BASE_CONFIG, "conflicts with a static peer"),
            ([MANAGED], BASE_CONFIG.replace("10.90.0.2/32", "10.90.0.128 /25"), "conflicts with a static peer"),
            ([MANAGED], BASE_CONFIG.replace("[Interface]", "[Interface]\nSaveConfig = true"), "SaveConfig disabled"),
        ):
            with self.subTest(error=error):
                self.base.write_text(base)
                self.want["peers"] = desired
                with self.assertRaisesRegex(agent.AgentError, error):
                    self.run_agent()
                self.assertEqual(self.synced, [])


if __name__ == "__main__":
    unittest.main()
