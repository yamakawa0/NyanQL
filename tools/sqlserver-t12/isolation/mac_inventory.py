"""T12-B-1。ローカルの照会だけを行い、識別子やコマンド出力を保存しない。"""
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import subprocess


class Unknown(Exception):
    """利用者に返せる固定分類。"""


def read(*command):
    try:
        result = subprocess.run(command, capture_output=True, timeout=12,
                                env={"PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "LC_ALL": "C"})
    except FileNotFoundError:
        raise Unknown("missing_command")
    except PermissionError:
        raise Unknown("permission")
    except (OSError, subprocess.TimeoutExpired):
        raise Unknown("unavailable")
    if re.search(rb'not permitted|permission denied|access denied|authorization', result.stderr, re.I):
        raise Unknown("permission")
    if result.returncode:
        raise Unknown("nonzero")
    if result.stderr.strip():
        raise Unknown("diagnostic")
    if not result.stdout.strip():
        raise Unknown("empty")
    try:
        return result.stdout.decode("utf-8").strip()
    except UnicodeError:
        raise Unknown("invalid")


def field(fn, *args):
    try:
        return fn(*args)
    except Unknown as error:
        return "unknown:" + error.args[0]


def match(value, pattern):
    if not re.fullmatch(pattern, value):
        raise Unknown("invalid")
    return value


def interfaces(raw):
    if not raw.strip():
        raise Unknown("empty")
    blocks = re.split(r'\n(?=\S)', raw)
    counts = dict.fromkeys(("interfaces", "up", "loopback_up", "nonloop_up_ipv4",
                            "nonloop_up_ipv6", "nonloop_active_ipv4", "nonloop_active_ipv6",
                            "tunnel_up", "bridge_up", "apple_peer_up", "en_active"), 0)
    seen = set()
    for block in blocks:
        header = re.fullmatch(r'([\w.-]+): flags=[0-9a-fA-F]+<([^>]*)> mtu \d+.*',
                              block.splitlines()[0])
        if not header or header[1] in seen:
            raise Unknown("invalid")
        seen.add(header[1])
        flags = header[2].split(",")
        status = re.findall(r'(?m)^\s*status:\s*(\S+)\s*$', block)
        if len(status) > 1 or any(s not in {"active", "inactive", "associated"} for s in status):
            raise Unknown("invalid")
        families = set()
        for line in block.splitlines()[1:]:
            fields = line.split()
            if not fields or fields[0] not in {"inet", "inet6"}:
                continue
            if len(fields) < 2:
                raise Unknown("incomplete")
            family, address = fields[:2]
            try:
                parsed = ipaddress.ip_address(address.split("%")[0])
            except ValueError:
                raise Unknown("invalid")
            if parsed.version != (6 if family == "inet6" else 4):
                raise Unknown("invalid")
            families.add(parsed.version)
        counts["interfaces"] += 1
        if "UP" not in flags:
            continue
        counts["up"] += 1
        if "LOOPBACK" in flags:
            counts["loopback_up"] += 1
            continue
        for family in families:
            counts["nonloop_up_ipv" + str(family)] += 1
            if status == ["active"]:
                counts["nonloop_active_ipv" + str(family)] += 1
        name = header[1]
        counts["tunnel_up"] += bool(re.fullmatch(r'(utun|gif|stf|ipsec)\d+', name))
        counts["bridge_up"] += bool(re.fullmatch(r'bridge\d+', name))
        counts["apple_peer_up"] += bool(re.fullmatch(r'(awdl|llw)\d+', name))
        counts["en_active"] += bool(re.fullmatch(r'en\d+', name) and status == ["active"])
    if not counts["loopback_up"]:
        raise Unknown("incomplete")
    return counts


def hardware(raw):
    if re.search(r'authorization|denied|privileges|permission', raw, re.I):
        raise Unknown("permission")
    blocks = raw.split("\n\n")
    ports = []
    for block in blocks:
        pair = re.fullmatch(r'Hardware Port: ([^\n]+)\nDevice: ([\w.-]+)\nEthernet Address: [^\n]+', block)
        if pair:
            ports.append(pair.groups())
        elif not (block.startswith("VLAN Configurations") or not block.strip()):
            raise Unknown("invalid")
    if not ports:
        raise Unknown("incomplete")
    return ports


def active_media(raw, ports):
    active = set()
    for block in re.split(r'\n(?=\S)', raw):
        if re.search(r'(?m)^\s*status: active$', block) and 'UP' in block.split('<', 1)[1].split('>', 1)[0].split(','):
            active.add(block.split(':', 1)[0])
    devices = {name: port for port, name in ports}
    for name in active:
        if re.fullmatch(r'en\d+', name) and not re.search(r'Wi-Fi|AirPort|Ethernet',
                                                           devices.get(name, ""), re.I):
            raise Unknown("incomplete")
    return {key: sum(name in active and bool(re.search(pattern, port, re.I)) for port, name in ports)
            for key, pattern in (("wifi", r'^Wi-Fi$|^AirPort$'), ("ethernet", r'Ethernet'))}


def listeners(raw, port):
    lines = raw.splitlines()
    if len(lines) < 3 or not lines[0].startswith("Active Internet connections") or not re.match(
            r'^Proto\s+Recv-Q\s+Send-Q\s+Local Address\s+Foreign Address\s+\(state\)', lines[1]):
        raise Unknown("incomplete")
    count = 0
    for line in lines[2:]:
        parts = line.split()
        if len(parts) != 6 or not re.fullmatch(r'tcp(?:4|6|46)', parts[0]) or not parts[1].isdigit() or not parts[2].isdigit():
            raise Unknown("invalid")
        endpoint = parts[3].rsplit('.', 1)
        if len(endpoint) != 2 or (not endpoint[1].isdigit() and endpoint[1] != '*'):
            raise Unknown("invalid")
        if parts[5] not in {"LISTEN", "CLOSED", "SYN_SENT", "SYN_RCVD", "SYN_RECEIVED", "ESTABLISHED",
                            "CLOSE_WAIT", "FIN_WAIT_1", "CLOSING", "LAST_ACK", "FIN_WAIT_2", "TIME_WAIT"}:
            raise Unknown("invalid")
        count += parts[5] == "LISTEN" and endpoint[1] == str(port)
    return count


def scoped_listener(port, ssh=False):
    raw = read("/usr/sbin/lsof", "-nP", "-a", "-iTCP:" + str(port), "-sTCP:LISTEN", "-Fpcn")
    matched = 0
    last = None
    for line in raw.splitlines():
        if re.fullmatch(r'p\d+', line) and last in (None, "name"):
            last = "pid"
        elif line.startswith("c") and line[1:] and last == "pid":
            command = line[1:]
            last = "command"
        elif re.fullmatch(r'f[0-9]+[rwu]?', line) and last in ("command", "name"):
            last = "fd"
        elif line.startswith("n") and line.endswith(":" + str(port)) and last == "fd":
            last = "name"
            address = line[1:].rsplit(":", 1)[0].strip("[]")
            if address == "*":
                loopback = False
            else:
                try:
                    loopback = ipaddress.ip_address(address.split("%")[0]).is_loopback
                except ValueError:
                    raise Unknown("invalid")
            matched += not ssh or (command == "ssh" and loopback)
        else:
            raise Unknown("invalid")
    if last != "name":
        raise Unknown("incomplete")
    return matched if matched else "unknown:no_positive_evidence"


def firewall(option, values):
    raw = read("/usr/libexec/ApplicationFirewall/socketfilterfw", option)
    if raw not in values:
        raise Unknown("invalid")
    return values[raw]


def asset(path, expected):
    try:
        h = hashlib.sha256()
        with path.open("rb") as stream:
            for chunk in iter(lambda: stream.read(1024 * 1024), b""):
                h.update(chunk)
    except OSError:
        raise Unknown("unavailable")
    return "match" if h.hexdigest() == expected else "mismatch"


def inventory():
    root = Path.home() / "NyanQL-stage04-efb9386"
    result = {
        "macos": field(lambda: match(read("/usr/bin/sw_vers", "-productVersion"), r'\d+(\.\d+){1,2}')),
        "cpu": field(lambda: match(read("/usr/bin/uname", "-m"), "arm64|x86_64")),
        "zip": field(asset, root / "NyanQL_macos-arm64.zip",
                     "e1429144ebe29bbfb95edf59771b3f4378764146384adfe5416618a7cad3b832"),
        "binary": field(asset, root / "extracted/release_package/NyanQL",
                        "d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02"),
        "port_18081_listeners": field(lambda: listeners(read("/usr/sbin/netstat", "-an", "-p", "tcp"), 18081)),
        "port_18081_visible": field(scoped_listener, 18081),
        "db_loopback_ssh_visible": field(scoped_listener, 11433, True),
        "application_firewall": field(firewall, "--getglobalstate", {
            "Firewall is disabled. (State = 0)": "disabled", "Firewall is enabled. (State = 1)": "enabled",
            "Firewall is enabled. (State = 2)": "enabled"}),
        "block_all": field(firewall, "--getblockall", {
            "Firewall has block all state set to enabled.": "enabled",
            "Firewall has block all state set to disabled.": "disabled"}),
        "ip_forwarding_v4": field(lambda: match(read("/usr/sbin/sysctl", "-n", "net.inet.ip.forwarding"), "[01]")),
        "ip_forwarding_v6": field(lambda: match(read("/usr/sbin/sysctl", "-n", "net.inet6.ip6.forwarding"), "[01]")),
        "pf_device_read_access": os.access("/dev/pf", os.R_OK),
    }
    try:
        raw = read("/sbin/ifconfig", "-a")
        result["interfaces"] = interfaces(raw)
    except Unknown as error:
        result["interfaces"] = result["active_media"] = "unknown:" + error.args[0]
    else:
        result["active_media"] = field(lambda: active_media(raw, hardware(
            read("/usr/sbin/networksetup", "-listallhardwareports"))))
    return result


if __name__ == "__main__":
    print(json.dumps(inventory(), indent=2))
