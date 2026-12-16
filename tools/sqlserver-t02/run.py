"""macOS ARM64配布候補のT02-A。引数は候補の保管ディレクトリ。"""

import concurrent.futures
from contextlib import ExitStack
from datetime import datetime, timezone
import errno
import hashlib
import json
import ipaddress
import os
from pathlib import Path
import platform
import secrets
import select
import signal
import socket
import subprocess
import sys
import tempfile
import time
from urllib.parse import quote, unquote, unquote_plus

from peer import certificate_files, session


VERSION = "sqlserver-test-efb9386"
PRODUCT = "efb9386a678aeb4180381e5455aa9d9f6e10e0a8"
BINARY = "extracted/release_package/NyanQL"
HERE = Path(__file__).resolve().parent
T01 = HERE.parent / "sqlserver-t01"
CLASS = {"config": "DBPasswordEnvの環境変数が未設定または空です",
         "network": "SQL Serverへのネットワーク接続に失敗しました",
         "tls": "SQL ServerとのTLS接続に失敗しました",
         "timeout": "SQL Serverへの接続確認が時間切れになりました"}
CASES = {"control": None, "A01": "config", "A02": "config", "A03": "network",
         "A04": "tls", "A05": "tls", "A06": "tls", "A07-prelogin": "timeout", "A07-TLS": "timeout"}
INIT = {"jsonrpc": "2.0", "id": 1, "method": "initialize",
        "params": {"protocolVersion": "2025-11-25", "capabilities": {},
                   "clientInfo": {"name": "T02", "version": "1"}}}


class Failure(Exception):
    """原文を含まない固定の判定名。"""


def require(condition, label):
    if not condition:
        raise Failure(label)


def now():
    return datetime.now(timezone.utc).isoformat(timespec="milliseconds")


def digest(path):
    with path.open("rb") as file:
        return hashlib.file_digest(file, "sha256").hexdigest()


MAX_STREAM_BYTES = 1024 * 1024
MAX_JSON_DEPTH = 32
MAX_EMBEDDED_BYTES = 64 * 1024
MAX_EMBEDDED_LEVELS = 3


def inspect_private(data, markers):
    # 入力そのもの、通常URL、フォームURLをすべて検査する。リテラルの+も保持する。
    try:
        text = data.decode("utf-8") if isinstance(data, bytes) else data
    except UnicodeError:
        raise Failure("invalid UTF-8") from None
    needles = [word.casefold() for word in (*markers, "sqlserver://", "TLS Handshake failed", "x509:",
                                            "dial tcp", "context deadline exceeded", "connection refused",
                                            "login failed for user")]
    pending = {text}
    seen = set()
    for _ in range(4):  # 生の値と、最大3段のURL復号
        next_forms = set()
        for value in pending:
            folded = value.casefold()
            require(not any(word in folded for word in needles), "privacy")
            for _ in range(2):  # 従来のJSONスラッシュ復号も維持する。
                folded = folded.replace(r"\/", "/")
                require(not any(word in folded for word in needles), "privacy")
            seen.add(value)
            next_forms.update((unquote(value), unquote_plus(value)))
        pending = next_forms - seen
        if not pending:
            return True
    raise Failure("URL nesting limit")


def read_json(text):
    def unique_object(pairs):
        result = {}
        for key, value in pairs:
            require(key not in result, "duplicate JSON key")
            result[key] = value
        return result

    def invalid_constant(_):
        raise Failure("invalid JSON")

    try:
        if isinstance(text, bytes):
            text = text.decode("utf-8")
        return json.loads(text, object_pairs_hook=unique_object, parse_constant=invalid_constant)
    except (ValueError, RecursionError):
        raise Failure("invalid JSON") from None


def inspect_json(value, markers, depth=0, embedded=0, expect_json_text=False):
    require(depth <= MAX_JSON_DEPTH, "JSON depth limit")
    require(not expect_json_text or isinstance(value, str), "invalid MCP text")
    if isinstance(value, dict):
        for key, item in value.items():
            inspect_private(key, markers)
            # NyanQLの成功したMCPテキストブロックにはJSON本文が入る。
            json_text = key == "text" and value.get("type") == "text"
            inspect_json(item, markers, depth + 1, embedded, json_text)
    elif isinstance(value, list):
        for item in value:
            inspect_json(item, markers, depth + 1, embedded)
    elif isinstance(value, str):
        inspect_private(value, markers)
        if expect_json_text or value.lstrip().startswith(("{", "[", '"')):
            require(embedded < MAX_EMBEDDED_LEVELS, "embedded JSON depth limit")
            require(len(value.encode("utf-8", errors="surrogatepass")) <= MAX_EMBEDDED_BYTES,
                    "embedded JSON size limit")
            inspect_json(read_json(value), markers, depth + 1, embedded + 1)


def execute(args, env, directory, timeout, result):
    start = time.monotonic()
    with subprocess.Popen(args, cwd=directory, env=env, stdin=subprocess.PIPE,
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE) as child:
        result["pid"] = child.pid
        try:
            out, err = child.communicate(json.dumps(INIT).encode() + b"\n", timeout=timeout)
        except subprocess.TimeoutExpired:
            result["watchdog"] = True
            raise Failure("watchdog")
        finally:
            if child.poll() is None:
                child.kill()
                result["forced"] = True
            child.wait()
            result.update(exit_code=child.returncode, elapsed_s=round(time.monotonic()-start, 3), reaped=True)
    return out, err


def check_output(case, level, out, err, markers, result):
    result["privacy"] = "FAIL"
    for data in (out, err):
        require(len(data) <= MAX_STREAM_BYTES, "stream size limit")
        inspect_private(data, markers)
    logs = [read_json(line) for line in err.splitlines()]
    for log in logs:
        inspect_json(log, markers)
        require(isinstance(log, dict) and isinstance(log.get("msg"), str), "invalid log event")
    reply = None
    if out:
        require(len(out.splitlines()) == 1, "MCP framing")
        reply = read_json(out)
        inspect_json(reply, markers)
    require(bool(logs), "missing stderr")
    events = [log["msg"] for log in logs]
    result["stdout_empty"] = not out
    result["reached_api_or_server"] = any(e in ("api_config_loaded", "http_server_starting",
                                                "mcp_stdio_starting") for e in events)
    require(events[:2] == ["starting", "config_loaded"] and logs[0]["binary_version"] == VERSION
            and logs[0]["go_version"] == "go1.27.4", "startup identity")
    if case == "control":
        require(events[2:] == ["api_config_loaded", "mcp_stdio_starting", "mcp_stdio_stopped"],
                "control startup")
        require(isinstance(reply, dict) and reply.get("jsonrpc") == "2.0"
                and type(reply.get("id")) is int and reply["id"] == INIT["id"]
                and "error" not in reply, "control envelope")
        body = reply.get("result")
        require(isinstance(body, dict) and body.get("protocolVersion") == INIT["params"]["protocolVersion"]
                and isinstance(body.get("serverInfo"), dict) and body["serverInfo"].get("version") == VERSION,
                "control initialize")
    else:
        require(events[2:] == ["database_connect_failed"] and not out, "startup boundary")
        error = logs[-1]
        category = next((name for name, message in CLASS.items() if error.get("database_error") == message),
                        "unclassified")
        result["classification"] = category
        require(category == CASES[case], "public classification")
        fields = {"time", "level", "msg", "error_type", "database_type", "database_error"}
        if level == "debug":
            fields.add("error_detail")
            require(error.get("error_detail") == CLASS[category], "debug detail")
        require(set(error) == fields and error["level"] == "ERROR" and error["database_type"] == "sqlserver"
                and error["error_type"] == "main.sqlServerConnectionError", "public error fields")
    result["privacy"] = "PASS"


def self_check(directory):
    marker = secrets.token_hex(16)
    for data in (marker, quote(marker + '/"日本'), json.dumps(marker + '"日本'),
                 "".join(f"%{b:02x}" for b in marker.encode()), 'sqlserver%3A%2F%2F',
                 'TLS Handshake failed'):
        try:
            inspect_private(data.encode(), [marker])
        except Failure as error:
            require(str(error) == "privacy", "privacy self-check")
            continue
        raise Failure("privacy self-check")
    require(inspect_private(b"ordinary log", [marker]), "clean log self-check")
    escaped = "".join(f"\\u{ord(c):04x}" for c in marker)
    try:
        check_output("A01", "debug", b"", ('{"error_detail":"' + escaped + '"}').encode(), [marker], {})
    except Failure as error:
        require(str(error) == "privacy", "JSON escape self-check")
    else:
        raise Failure("JSON escape self-check")
    record = {}
    try:
        execute([sys.executable, "-c", "import time; time.sleep(5)"], {}, directory, 0.2, record)
    except Failure as error:
        require(str(error) == "watchdog" and record["forced"] and record["reaped"], "watchdog self-check")
    else:
        raise Failure("watchdog self-check")
    for out, err in [(b"", b""), (b"", b"{"), (b"unexpected", b'{"msg":"other"}')]:
        try:
            check_output("A01", "debug", out, err, [marker], {})
        except (Failure, ValueError, KeyError):
            continue
        raise Failure("response self-check")


def refused(host, port):
    # 数値のループバックアドレスのみ。第三者のサービスが存在すれば実行前に中止する。
    require(ipaddress.ip_address(host).is_loopback, "wrong-host address")
    with socket.socket(socket.AF_INET6, socket.SOCK_STREAM) as probe:
        probe.settimeout(1)
        require(probe.connect_ex((host, port)) == errno.ECONNREFUSED, "wrong-host fixture")


def trial(binary, fixtures, contexts, case, level, result):
    # 合成DB名・利用者・各パスワードに別々のマーカーを使う。子環境を親から継承しない。
    tokens = [secrets.token_hex(16) for _ in range(5)]
    special = '/ "日本@:&%?+'
    username, dbname, password, fallback = [token + special for token in tokens[:4]]
    variable = "T02_" + tokens[-1]
    env = {"HOME": str(fixtures), "GIN_MODE": "release"}
    if case != "A01":
        env[variable] = "" if case == "A02" else password
    with ExitStack() as stack:
        listener = stack.enter_context(socket.socket(socket.AF_INET, socket.SOCK_STREAM))
        listener.bind(("127.0.0.1", 0))
        listener.listen()
        host, port = listener.getsockname()
        if case == "A03":
            # IPv4の正ホストと同じポートを使い、IPv6の誤ホストは空けておく。
            with socket.create_connection((host, port), timeout=1), listener.accept()[0]:
                pass
            host = "::1"
            refused(host, port)
            result["wrong_host_refused_before"] = True

        cfg = {"DBType": "sqlserver", "DBHost": host, "DBPort": str(port), "DBName": dbname,
               "DBUser": username, "DBPasswordEnv": variable, "DBPassword": fallback,
               "DBCAFile": str(fixtures/"ca.pem"), "DBTrustServerCertificate": False,
               "log": {"EnableLogging": False, "Level": level}}
        config = fixtures / "config.json"
        config.write_text(json.dumps(cfg))
        trace = result["peer"] = []
        peer = None
        if case not in ("A01", "A02", "A03"):
            pool = stack.enter_context(concurrent.futures.ThreadPoolExecutor(max_workers=1))
            peer = pool.submit(session, listener, contexts.get(case, contexts["control"]), case, trace)
        args = [str(binary), "--config", str(config), "--api", str(T01/"api.json"), "--mcp-server", "t01"]
        out, err = execute(args, env, fixtures, 50, result)
        if peer is not None:
            peer.result(timeout=5)
        if case == "A03":
            refused(host, port)
            result["wrong_host_refused_after"] = True
        require(not select.select([listener], [], [], 0)[0], "unexpected pending connection")
        check_output(case, level, out, err, tokens + [username, dbname, password, fallback, variable], result)
        require(result["exit_code"] == (0 if case == "control" else 1), "product exit code")
        if case == "control":
            expected = ["accept", "prelogin", "client_hello", "server_flight", "tls_established", "ping", "peer_eof"]
        elif CASES[case] == "tls":
            expected = ["accept", "prelogin", "client_hello", "server_flight"]
            require(trace[:-1] == expected and trace[-1] in ("peer_eof", "peer_alert"), "certificate rejection")
            return
        elif CASES[case] == "timeout":
            expected = ["accept", "prelogin"]
            if case == "A07-TLS":
                expected.append("client_hello")
            expected.append("peer_eof")
            require(29 <= result["elapsed_s"] <= 40, "30-second budget")
        else:
            expected = []
        require(trace == expected, "peer stages")


def main(root):
    os.umask(0o077)
    require(platform.system() == "Darwin" and platform.machine() == "arm64", "platform")
    manifest = {name: value for value, name in
                (line.split("  ", 1) for line in (T01/"bundle.sha256").read_text().splitlines())}
    artifacts = {name: digest(root/name) for name in ("NyanQL_macos-arm64.zip", BINARY)}
    require(all(manifest[name] == value for name, value in artifacts.items()), "candidate digest")
    for name in ("api.json", "select-one.js", "connection-info.js"):
        require(digest(T01/name) == manifest["fixtures/"+name], "API fixture digest")
    dest = Path(tempfile.mkdtemp(prefix="nyanql-t02-result-", dir="/private/tmp")) / "result.json"
    print(dest, flush=True)
    report = {"product": PRODUCT, "sha256": artifacts, "started": now(), "os": platform.mac_ver()[0],
              "arch": platform.machine(), "runs": [], "runner_sha256": digest(Path(__file__)),
              "peer_sha256": digest(HERE/"peer.py")}
    with tempfile.TemporaryDirectory(prefix="nyanql-t02-fixture-", dir="/private/tmp") as work:
        fixtures = Path(work)
        self_check(fixtures)
        contexts = certificate_files(fixtures)
        for case in CASES:
            for level in ("info", "debug"):
                row = {"case": case, "level": level, "started": now(), "forced": False, "watchdog": False}
                report["runs"].append(row)
                try:
                    trial(root/BINARY, fixtures, contexts, case, level, row)
                    row["status"] = "PASS"
                except Failure as e:
                    row.update(status="FAIL", reason=str(e))
                except Exception as e:
                    row.update(status="FAIL", reason=type(e).__name__)
                row["ended"] = now()
                dest.write_text(json.dumps(report, ensure_ascii=False, indent=2)+"\n")
                print(case, level, row["status"], row.get("reason", ""), flush=True)
    report.update(ended=now(), fixtures_removed=not fixtures.exists())
    dest.write_text(json.dumps(report, ensure_ascii=False, indent=2)+"\n")
    return int(not (report["fixtures_removed"] and all(r["status"] == "PASS" for r in report["runs"])))


if __name__ == "__main__":
    def stop(signum, frame):
        raise KeyboardInterrupt
    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGHUP, stop)
    sys.exit(main(Path(sys.argv[1]).resolve()))
