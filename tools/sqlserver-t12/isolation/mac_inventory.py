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


def interface_records(raw):
    if not raw.strip():
        raise Unknown("empty")
    blocks = re.split(r'\n(?=\S)', raw)
    seen = set()
    for block in blocks:
        header = re.fullmatch(r'([\w.-]+): flags=[0-9a-fA-F]+<([^>]*)> mtu \d+.*',
                              block.splitlines()[0])
        if not header or header[1] in seen:
            raise Unknown("invalid")
        seen.add(header[1])
        flags = header[2].split(",")
        status = None
        families = set()
        for line in block.splitlines()[1:]:
            line = line.strip()
            if re.match(r'status\b', line):
                value = re.fullmatch(r'status:[ \t]+(active|inactive|associated)', line)
                if not value or status is not None:
                    raise Unknown("invalid")
                status = value[1]
                continue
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
        yield header[1], flags, status, families


def interfaces(raw):
    counts = dict.fromkeys(("interfaces", "up", "loopback_up", "nonloop_up_ipv4",
                            "nonloop_up_ipv6", "nonloop_active_ipv4", "nonloop_active_ipv6",
                            "tunnel_up", "bridge_up", "apple_peer_up", "en_active"), 0)
    for name, flags, status, families in interface_records(raw):
        counts["interfaces"] += 1
        if "UP" not in flags:
            continue
        counts["up"] += 1
        if "LOOPBACK" in flags:
            counts["loopback_up"] += 1
            continue
        for family in families:
            counts["nonloop_up_ipv" + str(family)] += 1
            if status == "active":
                counts["nonloop_active_ipv" + str(family)] += 1
        counts["tunnel_up"] += bool(re.fullmatch(r'(utun|gif|stf|ipsec)\d+', name))
        counts["bridge_up"] += bool(re.fullmatch(r'bridge\d+', name))
        counts["apple_peer_up"] += bool(re.fullmatch(r'(awdl|llw)\d+', name))
        counts["en_active"] += bool(re.fullmatch(r'en\d+', name) and status == "active")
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
    devices = {}
    for port, name in ports:
        label = port.casefold()
        if name in devices and devices[name] != label:
            raise Unknown("invalid")
        devices[name] = label

    counts = {"wifi": 0, "ethernet": 0}
    for name, flags, status, _ in interface_records(raw):
        if "UP" not in flags or "LOOPBACK" in flags or status != "active":
            continue
        label = devices.get(name, "")
        if label in ("wi-fi", "airport"):
            counts["wifi"] += 1
        elif re.fullmatch(r'(?:(?:built-in|thunderbolt|usb) )?ethernet|ethernet adapter \(en[0-9]+\)', label):
            counts["ethernet"] += 1
        elif not label and re.fullmatch(r'(?:awdl|llw|bridge|utun|gif|stf|ipsec)[0-9]+', name):
            continue
        else:
            raise Unknown("incomplete")
    return counts


def endpoint_port(endpoint, protocol):
    host, separator, service = endpoint.rpartition(".")
    if not separator or not host:
        raise Unknown("invalid")
    if host != "*":
        address, scoped, zone = host.partition("%")
        if scoped and not re.fullmatch(r'[a-zA-Z0-9_-]+', zone):
            raise Unknown("invalid")
        try:
            ip = ipaddress.ip_address(address)
        except ValueError:
            raise Unknown("invalid")
        if (scoped and ip.version != 6) or protocol not in (f"tcp{ip.version}", "tcp46"):
            raise Unknown("invalid")
    if service == "*":
        return None
    if not re.fullmatch(r'[1-9][0-9]{0,4}', service) or int(service) > 65535:
        raise Unknown("invalid")
    return int(service)


def listeners(raw, port):
    lines = raw.splitlines()
    if (len(lines) < 3 or lines[0].split() != "Active Internet connections (including servers)".split()
            or lines[1].split() != "Proto Recv-Q Send-Q Local Address Foreign Address (state)".split()):
        raise Unknown("incomplete")
    count = 0
    for line in lines[2:]:
        parts = line.split()
        if len(parts) != 6:
            raise Unknown("invalid")
        protocol, recv_queue, send_queue, local, foreign, state = parts
        if protocol not in ("tcp4", "tcp6", "tcp46") or not all(
                re.fullmatch(r'[0-9]+', queue) for queue in (recv_queue, send_queue)):
            raise Unknown("invalid")
        local_port = endpoint_port(local, protocol)
        endpoint_port(foreign, protocol)
        if state == "LISTEN" and local_port is None:
            raise Unknown("invalid")
        if state not in {"LISTEN", "CLOSED", "SYN_SENT", "SYN_RCVD", "SYN_RECEIVED", "ESTABLISHED",
                         "CLOSE_WAIT", "FIN_WAIT_1", "CLOSING", "LAST_ACK", "FIN_WAIT_2", "TIME_WAIT"}:
            raise Unknown("invalid")
        count += state == "LISTEN" and local_port == port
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
        "port_18081_listeners": field(lambda: listeners(read("/usr/sbin/netstat", "-anl", "-p", "tcp"), 18081)),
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
