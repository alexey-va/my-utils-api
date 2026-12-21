#!/usr/bin/env python3
"""Exercise accounting, including a lost heartbeat and a reused address."""

import importlib.util
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("traffic", Path(__file__).parents[1] / "traffic-counters.py")
traffic = importlib.util.module_from_spec(spec)
spec.loader.exec_module(traffic)
CHAIN = "MYUTILS-WG-TRAFFIC"
OPTIONS = [CHAIN, "wg-users", "ens3", "awg-exit+", "0x51890"]
HEADER = ["*mangle", f":{CHAIN} - [0:0]", f"[7:468] -A FORWARD -j {CHAIN}"]
PEERS = [{"allowedIp": f"10.89.0.{i}/32", "publicKey": f"fixture{i}"} for i in range(2, 33)]


def snapshot(lines):
    return "\n".join([*HEADER, *lines, "COMMIT", ""])


def rules(peers):
    return traffic.plan(snapshot([]), peers, *OPTIONS)[1]


class TestTraffic(unittest.TestCase):
    def test_idle_heartbeat_reads_once_and_does_not_restore(self):
        current = rules(PEERS)
        self.assertEqual(len(current), 124)
        # Reordering peers is cosmetic. Lost or repeated reports leave kernel counters intact.
        for value in (500, 500, 950):
            dump = snapshot([line.replace("[0:0]", f"[13:{value}]") for line in current])
            with tempfile.TemporaryDirectory() as d:
                desired = Path(d) / "desired"
                desired.write_text(json.dumps({"peers": PEERS[::-1]}))
                with patch.object(sys, "argv", ["agent", str(desired), *OPTIONS]), \
                     patch.object(traffic.subprocess, "run", return_value=subprocess.CompletedProcess([], 0, stdout=dump)) as run, \
                     patch.object(traffic.json, "dump") as output:
                    traffic.main()
                    self.assertEqual(run.call_count, 1)
                    self.assertEqual(run.call_args.args[0], ["iptables-save", "-c", "-t", "mangle"])
                    data = output.call_args.args[0]
                    self.assertEqual(len(data), 31)
                    self.assertTrue(all(n == value for row in data.values() for n in row.values()))

    def test_changes_are_scoped_to_affected_peers(self):
        initial = [rule.replace("[0:0]", "[10:567]") for rule in rules(PEERS)]
        data, edits = traffic.plan(snapshot(initial), PEERS[1:], *OPTIONS)
        self.assertEqual(len(edits), 4)
        self.assertTrue(all(rule.startswith(f"-D {CHAIN} ") and "10.89.0.2/32 " in rule for rule in edits))
        self.assertEqual(data["fixture3"]["ruUploadBytes"], 567)
        data, edits = traffic.plan(snapshot([line for line in initial if "myutils:10.89.0.2:ru-upload:" not in line]), PEERS, *OPTIONS)
        self.assertEqual(len(edits), 7)
        self.assertEqual(data["fixture2"]["ruUploadBytes"], 0)
        self.assertEqual(data["fixture2"]["nonRuUploadBytes"], 567)
        data, edits = traffic.plan(snapshot(initial), [{**PEERS[0], "publicKey": "replacement"}, *PEERS[1:]], *OPTIONS)
        self.assertEqual(len(edits), 8)
        self.assertEqual(sum(data["replacement"].values()), 0)
        self.assertEqual(sum("[0:0]" in e for e in edits), 4)
        self.assertNotIn("fixture2", data)
        self.assertEqual(traffic.plan(snapshot(initial), PEERS, *OPTIONS[:-1], "0x00051890")[1], [])

    def test_upgrade_never_inherits_a_previous_owners_bytes(self):
        legacy = [line.rsplit(":", 1)[0].replace("[0:0]", f"[1:{i+300}]") + " -j RETURN"
                  for i, line in enumerate(rules(PEERS[:2]))]
        data, edits = traffic.plan(snapshot(legacy), PEERS[:2], *OPTIONS)
        self.assertEqual(sum(sum(row.values()) for row in data.values()), 0)
        self.assertEqual(sum("[0:0]" in e for e in edits), 8)
        self.assertEqual(len(edits), 16)

    def test_typed_bytes_and_config_repair_preserve_owned_counters(self):
        lines = [line.replace("[0:0]", f"[1:{i+300}]") for i, line in enumerate(rules(PEERS[:1]))]
        data, edits = traffic.plan(snapshot(lines), PEERS[:1], *OPTIONS[:-1], "0x1234")
        self.assertEqual(data["fixture2"], {"ruUploadBytes": 300, "nonRuUploadBytes": 301,
                                           "ruDownloadBytes": 302, "nonRuDownloadBytes": 303})
        self.assertEqual(len(edits), 8)
        self.assertIn("[1:300] -A", edits[4])
        self.assertIn("--mark 0x1234", edits[4])

    def test_refuse_unusable_input_without_writing(self):
        for dump in ("", "*mangle\n", snapshot([f"[0:0] -A {CHAIN} -j ACCEPT"]),
                     snapshot([HEADER[-1]]), snapshot(rules(PEERS[:1]) * 2)):
            with self.assertRaises(ValueError):
                traffic.plan(dump, PEERS, *OPTIONS)
        self.assertEqual(traffic.plan("*mangle\nCOMMIT\n", [], *OPTIONS)[1],
                         [f":{CHAIN} - [0:0]", f"-I FORWARD 1 -j {CHAIN}"])
        self.assertEqual(traffic.plan(snapshot([]), [], *OPTIONS), ({}, []))


if __name__ == "__main__":
    unittest.main()
