"""合成応答。子プロセス、ソケット、端末の設定にはアクセスしない。"""
import hashlib
import io
import json
from pathlib import Path
import subprocess
import unittest
from unittest.mock import patch

import mac_inventory as mac


LOOP = "lo0: flags=8049<UP,LOOPBACK,RUNNING> mtu 16384\n\tinet 127.0.0.1\n\tinet6 ::1"
V4 = "\n\tinet 192.0.2.19"
V6 = "\n\tinet6 2001:db8::19"
EN = "\nen1: flags=8863<UP,RUNNING> mtu 1500\n\tstatus: active"
PORTS = "Hardware Port: Wi-Fi\nDevice: en1\nEthernet Address: 02:00:00:00:00:01"
TABLE = "Active Internet connections (including servers)\nProto Recv-Q Send-Q Local Address Foreign Address (state)\n"
LISTEN = "tcp46 0 0 *.18081 *.* LISTEN"
ESTABLISHED = "tcp4 0 0 192.0.2.19.18081 192.0.2.22.9999 ESTABLISHED"


class InventoryTest(unittest.TestCase):
    def test_family_and_interface_counts(self):
        for addresses, v4, v6 in ((V4, 1, 0), (V6, 0, 1), (V4 + V6 + V6, 1, 1)):
            with self.subTest(addresses=(v4, v6)):
                counts = mac.interfaces(LOOP + EN + addresses)
                self.assertEqual((counts["nonloop_up_ipv4"], counts["nonloop_up_ipv6"]), (v4, v6))
                self.assertEqual((counts["nonloop_active_ipv4"], counts["nonloop_active_ipv6"]), (v4, v6))
        several = LOOP + EN + V4 + "\nutun7: flags=51<UP,RUNNING> mtu 1400" + V6
        counts = mac.interfaces(several)
        self.assertEqual((counts["interfaces"], counts["tunnel_up"], counts["nonloop_active_ipv6"]), (3, 1, 0))
        inactive = LOOP + "\nstf0: flags=0<> mtu 1280"
        self.assertEqual(mac.interfaces(inactive)["up"], 1)
        hw = mac.hardware(PORTS)
        self.assertEqual(mac.active_media(several, hw), {"wifi": 1, "ethernet": 0})
        self.assertEqual(mac.field(mac.active_media, several, [("Ethernet", "en9")]), "unknown:incomplete")

    def test_incomplete_observations(self):
        for bad in ("", EN.strip(), LOOP + "\nbroken", LOOP + EN + "\n\tinet",
                    LOOP + EN + "\n\tinet6 192.0.2.19", LOOP + EN + EN):
            with self.subTest():
                self.assertTrue(mac.field(mac.interfaces, bad).startswith("unknown:"))
        for bad in ("", "private fixture", "Hardware Port: Wi-Fi\nDevice: en1"):
            self.assertTrue(mac.field(mac.hardware, bad).startswith("unknown:"))
        self.assertEqual(mac.field(mac.hardware, "AuthorizationCreate() failed"), "unknown:permission")

    def test_port_table_and_local_evidence(self):
        self.assertEqual(mac.listeners(TABLE + LISTEN, 18081), 1)
        self.assertEqual(mac.listeners(TABLE + ESTABLISHED, 18081), 0)
        for bad in ("", TABLE, TABLE + LISTEN + "\ninvalid", TABLE + LISTEN.replace("LISTEN", "MISSING")):
            self.assertTrue(mac.field(mac.listeners, bad, 18081).startswith("unknown:"))
        record = "p987\ncssh\nf5\nn127.0.0.1:11433"
        for raw, expected in ((record, 1), (record.replace("127.0.0.1", "*"), "unknown:no_positive_evidence"),
                              (record.replace("cssh", "cother"), "unknown:no_positive_evidence"),
                              (record.replace("n127", "x127"), "unknown:invalid"),
                              (record.split("\n", 1)[1], "unknown:invalid"),
                              (record + "\nf6", "unknown:incomplete")):
            with patch.object(mac, "read", return_value=raw):
                self.assertEqual(mac.field(mac.scoped_listener, 11433, True), expected)

    def test_command_failure_channels(self):
        cases = [(FileNotFoundError(), "missing_command"), (PermissionError(), "permission"),
                 (subprocess.TimeoutExpired("private fixture", 12), "unavailable"),
                 ((1, b"private fixture", b""), "nonzero"), ((0, b"", b""), "empty"),
                 ((0, b"partial", b"permission denied"), "permission"),
                 ((0, b"partial", b"private diagnostic"), "diagnostic"),
                 ((0, b"\xff", b""), "invalid")]
        for item, reason in cases:
            with self.subTest(reason=reason):
                args = ({"side_effect": item} if isinstance(item, Exception) else
                        {"return_value": subprocess.CompletedProcess("private path", *item)})
                with patch.object(mac.subprocess, "run", **args):
                    self.assertEqual(mac.field(mac.read, "/private/fixture"), "unknown:" + reason)

    def test_read_only_commands_and_filtered_output(self):
        # 許可した引数完全一致以外は失敗。識別値を入力にだけ混入させる。
        entries = {
            ("/usr/bin/sw_vers", "-productVersion"): "26.6",
            ("/usr/bin/uname", "-m"): "arm64",
            ("/sbin/ifconfig", "-a"): LOOP + EN + V4 + V6 + "\n\tether 02:00:00:00:00:01",
            ("/usr/sbin/networksetup", "-listallhardwareports"): PORTS,
            ("/usr/sbin/netstat", "-an", "-p", "tcp"): TABLE + LISTEN,
            ("/usr/sbin/lsof", "-nP", "-a", "-iTCP:18081", "-sTCP:LISTEN", "-Fpcn"):
                "p883\ncprivate-process\nf2\nn*:18081",
            ("/usr/sbin/lsof", "-nP", "-a", "-iTCP:11433", "-sTCP:LISTEN", "-Fpcn"):
                "p884\ncssh\nf7\nn127.0.0.1:11433",
            ("/usr/libexec/ApplicationFirewall/socketfilterfw", "--getglobalstate"): "Firewall is enabled. (State = 1)",
            ("/usr/libexec/ApplicationFirewall/socketfilterfw", "--getblockall"): "Firewall has block all state set to disabled.",
            ("/usr/sbin/sysctl", "-n", "net.inet.ip.forwarding"): "0",
            ("/usr/sbin/sysctl", "-n", "net.inet6.ip6.forwarding"): "1",
        }
        with patch.object(mac, "read", side_effect=lambda *args: entries[args]) as read, \
                patch.object(mac, "asset", return_value="match"), patch.object(mac.os, "access", return_value=False):
            result = mac.inventory()
        self.assertEqual([result[k] for k in ("port_18081_visible", "port_18081_listeners", "db_loopback_ssh_visible")],
                         [1, 1, 1])
        self.assertEqual(set(call.args for call in read.call_args_list), set(entries))
        text = json.dumps(result)
        for marker in ("private-process", "883", "192.0.2.19", "2001:db8", "02:00:", "127.0.0.1", "en1", "lo0"):
            self.assertNotIn(marker, text)
        with patch.object(mac, "read", return_value="private-token-fixture"):
            self.assertEqual(mac.field(mac.firewall, "--getglobalstate", {}), "unknown:invalid")

    def test_hash_reports(self):
        with patch.object(Path, "open", side_effect=PermissionError()):
            self.assertEqual(mac.field(mac.asset, Path("private"), ""), "unknown:unavailable")
        for digest, expected in ((hashlib.sha256(b"fixed").hexdigest(), "match"), ("wrong", "mismatch")):
            with patch.object(Path, "open", return_value=io.BytesIO(b"fixed")):
                self.assertEqual(mac.asset(Path("private"), digest), expected)


if __name__ == "__main__":
    unittest.main()
