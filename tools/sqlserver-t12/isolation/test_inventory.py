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
LONG_IPV6 = "2001:db8:1234:5678:9abc:def0:1111:2222"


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

    def test_review_port_table(self):
        cases = [
            ("P01", TABLE + LISTEN, 1),
            ("P02", TABLE + LISTEN.replace("tcp46", "tcp4"), 1),
            ("P03", TABLE + "tcp6 0 0 ::1.18081 *.* LISTEN", 1),
            ("P04", TABLE + "tcp4 0 0 127.0.0.1.18081 *.* LISTEN\ntcp6 0 0 ::1.18081 *.* LISTEN", 2),
            ("P05", TABLE + ESTABLISHED, 0),
            ("P06", TABLE.replace(" (including servers)", "") + ESTABLISHED, "unknown:incomplete"),
            ("P07", TABLE.replace("including", "excluding") + ESTABLISHED, "unknown:incomplete"),
            ("P08", TABLE + "tcp4 0 0 192.0.2.19 *.* LISTEN", "unknown:invalid"),
            ("P09", TABLE + "tcp4 0 0 *.65536 *.* LISTEN", "unknown:invalid"),
            ("P10", TABLE + "tcp4 0 0 .18081 *.* LISTEN", "unknown:invalid"),
            ("P11", TABLE + ESTABLISHED + "\ntcp46 0 0 *.18081", "unknown:invalid"),
            ("P12", TABLE, "unknown:incomplete"),
            ("P13", TABLE.replace("(state)", "(state) unexpected") + ESTABLISHED, "unknown:incomplete"),
            ("P14", TABLE + "tcp4 0 0 *.abc *.* LISTEN", "unknown:invalid"),
            ("P15", TABLE + "tcp4 0 0 *.18081 *.* garbage", "unknown:invalid"),
        ]
        for name, table, expected in cases:
            with self.subTest(case=name):
                actual = mac.field(mac.listeners, table, 18081)
                self.assertIs(type(actual), type(expected))
                self.assertEqual(actual, expected)

    def test_long_ipv6_on_unrelated_connection(self):
        for side in ("local", "peer"):
            for count in (0, 1):
                for host, expected in ((LONG_IPV6, count), (LONG_IPV6[:16], "unknown:invalid"),
                                       ("fe80::1234:5678%fixture0", count)):
                    with self.subTest(side=side, count=count, expected=expected):
                        local, peer = (host, "::1") if side == "local" else ("::1", host)
                        row = f"tcp6 0 0 {local}.40000 {peer}.41000 ESTABLISHED"
                        table = TABLE + (LISTEN + "\n" if count else "") + row
                        self.assertEqual(mac.field(mac.listeners, table, 18081), expected)

    def test_incomplete_long_listing(self):
        incomplete_host = "fe80:1234:5678:9abc:def0:1111:2222:333%fixture0"[:39]
        self.assertTrue(incomplete_host.endswith("%"))
        for suffix in (f"tcp6 0 0 {incomplete_host}.40000 ::1.41000 ESTABLISHED",
                       "Some tcp sockets may have been created.",
                       "Some tcp sockets may have been deleted.",
                       "Some tcp sockets may have been created or deleted"):
            with self.subTest(suffix=suffix):
                self.assertEqual(mac.field(mac.listeners, TABLE + LISTEN + "\n" + suffix, 18081),
                                 "unknown:invalid")

    def test_review_media(self):
        wifi = {"wifi": 1, "ethernet": 0}
        wired = {"wifi": 0, "ethernet": 1}
        for name, status, medium, expected in (
                ("M01", "status: active", "Wi-Fi", wifi),
                ("M02", "status: active", "Ethernet", wired),
                ("M03", "status:  active", "Wi-Fi", wifi),
                ("M04", "status:\tactive", "Ethernet", wired),
                ("M05", "status: active  ", "Wi-Fi", wifi),
                ("M06", "status: active", "Wi-Fi 2", "unknown:incomplete"),
                ("M07", "status: active", "USB Wi-Fi", "unknown:incomplete"),
                ("M08", "status: active", "Unrecognized", "unknown:incomplete"),
                ("M09", "status:", "Wi-Fi", "unknown:invalid"),
                ("M10", "status: active typo", "Ethernet", "unknown:invalid")):
            with self.subTest(case=name):
                raw = LOOP + EN.replace("status: active", status) + V4
                info = mac.field(mac.interfaces, raw)
                if expected == "unknown:invalid":
                    self.assertEqual(info, expected)
                else:
                    self.assertEqual((info["en_active"], info["nonloop_active_ipv4"]), (1, 1))
                ports = mac.hardware(PORTS.replace("Wi-Fi", medium))
                self.assertEqual(mac.field(mac.active_media, raw, ports), expected)
        with self.subTest(case="M11"):
            self.assertEqual(mac.field(mac.active_media, LOOP + EN + V4, [("Wi-Fi", "en1"), ("Ethernet", "en1")]),
                             "unknown:invalid")

    def test_port_formats_and_incomplete_rows(self):
        spaced = TABLE.replace(" ", "\t  ")
        for protocol, local, foreign, state, expected in (
                ("tcp6", "fe80::1%en1.18081", "*.*", "LISTEN", 1),
                ("tcp6", "2001:db8::1.65535", "*.1", "ESTABLISHED", 0),
                ("tcp4", "*.*", "*.*", "CLOSED", 0),
                ("tcp4", "*.1", "*.*", "LISTEN", 0),
                ("tcp4", "*.65535", "*.*", "LISTEN", 0),
                ("tcp4", "*.18081", "192.0.2.22", "ESTABLISHED", "unknown:invalid"),
                ("tcp6", "2001:db8:1234:56.18081", "*.*", "LISTEN", "unknown:invalid"),
                ("tcp6", "fe80::1%.18081", "*.*", "LISTEN", "unknown:invalid"),
                ("tcp6", "fe80::1%en1%en2.18081", "*.*", "LISTEN", "unknown:invalid"),
                ("tcp4", "::1.18081", "*.*", "LISTEN", "unknown:invalid"),
                ("tcp6", "192.0.2.19.18081", "*.*", "LISTEN", "unknown:invalid"),
                ("tcp4", "192.0.2.19.", "*.*", "LISTEN", "unknown:invalid"),
                ("tcp4", "192.0.2.19.private-fixture", "*.*", "LISTEN", "unknown:invalid"),
                ("tcp4", "*.18081", "*.-1", "ESTABLISHED", "unknown:invalid"),
                ("tcp4", "*.*", "*.*", "LISTEN", "unknown:invalid")):
            with self.subTest(protocol=protocol, state=state, expected=expected):
                row = f"{protocol} 0 0 {local} {foreign} {state}"
                self.assertEqual(mac.field(mac.listeners, spaced + row, 18081), expected)

    def test_media_status_and_duplicate_devices(self):
        raw = LOOP + EN + V4
        wifi = {"wifi": 1, "ethernet": 0}
        ports = mac.hardware(PORTS + "\n\n" + PORTS)
        self.assertEqual(mac.active_media(raw, ports), wifi)
        conflict = mac.hardware(PORTS + "\n\n" + PORTS.replace("Wi-Fi", "Ethernet"))
        self.assertEqual(mac.field(mac.active_media, raw, conflict), "unknown:invalid")
        for status in ("", "status: inactive", "status: associated"):
            with self.subTest(status=status):
                modified = raw.replace("status: active", status)
                info = mac.interfaces(modified)
                self.assertEqual((info["nonloop_up_ipv4"], info["en_active"]), (1, 0))
                self.assertEqual(mac.active_media(modified, ports), {"wifi": 0, "ethernet": 0})
        no_up = raw.replace("UP,RUNNING", "RUNNING")
        self.assertEqual(mac.interfaces(no_up)["en_active"], 0)
        self.assertEqual(mac.active_media(no_up, ports), {"wifi": 0, "ethernet": 0})
        both = raw + EN.replace("en1:", "en2:").replace(": active", ":\tactive") + V6
        self.assertEqual(mac.interfaces(both)["en_active"], 2)
        self.assertEqual(mac.active_media(both, ports + [("USB Ethernet", "en2")]), {"wifi": 1, "ethernet": 1})
        for status in ("status: active\n\tstatus: active", "status: active\n\tstatus:",
                       "status: unexpected", "status: active extra"):
            with self.subTest(status=status):
                modified = raw.replace("status: active", status)
                self.assertEqual(mac.field(mac.interfaces, modified), "unknown:invalid")
                self.assertEqual(mac.field(mac.active_media, modified, ports), "unknown:invalid")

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
            ("/usr/sbin/netstat", "-anl", "-p", "tcp"):
                TABLE + LISTEN + f"\ntcp6 0 0 {LONG_IPV6}.40000 fe80::1%fixture0.41000 ESTABLISHED",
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
        self.assertEqual([call.args for call in read.call_args_list if call.args[0] == "/usr/sbin/netstat"],
                         [("/usr/sbin/netstat", "-anl", "-p", "tcp")])
        text = json.dumps(result)
        for marker in ("private-process", "883", "192.0.2.19", "2001:db8", "02:00:", "127.0.0.1", "en1", "lo0",
                       "fixture0", "Active Internet connections", "ESTABLISHED"):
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
