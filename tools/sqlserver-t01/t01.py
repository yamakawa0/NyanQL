"""macOSの配布候補を使うSQL Server T01専用MCPクライアント。"""

import datetime
import getpass
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import signal
import ssl
import subprocess
import sys
import tempfile
import warnings

VERSION = "sqlserver-test-efb9386"
PRODUCT = "efb9386a678aeb4180381e5455aa9d9f6e10e0a8"
PROTOCOL = "2025-11-25"
PASSWORD = "NYANQL_SQLSERVER_LIVE_PASSWORD"
BINARY = "extracted/release_package/NyanQL"
REFERENCE = {"product_version": "17.0.5065.9", "edition": "Standard Developer Edition (64-bit)",
             "compatibility_level": 170}


class Failure(Exception):
    """固定文だけを結果に保存する。"""


def check(condition, label):
    if not condition:
        raise Failure(label)


def utc():
    return datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="seconds")


def verify(root, manifest):
    hashes = {}
    for entry in manifest.read_text().splitlines():
        expected, name = entry.split("  ", 1)
        digest = hashlib.sha256()
        with (root / name).open("rb") as data:
            for chunk in iter(lambda: data.read(1048576), b""):
                digest.update(chunk)
        check(digest.hexdigest() == expected, "SHA-256不一致 " + name)
        hashes[name] = expected
    return hashes


def send(proc, method, params, request_id=None):
    request = {"jsonrpc": "2.0", "method": method, "params": params}
    if request_id is not None:
        request["id"] = request_id
    proc.stdin.write(json.dumps(request).encode() + b"\n")
    proc.stdin.flush()
    if request_id is None:
        return
    line = proc.stdout.readline(65537)
    check(line.endswith(b"\n") and len(line) <= 65536, "MCP応答欠落または過大")
    response = json.loads(line)
    check(isinstance(response, dict) and response.get("jsonrpc") == "2.0"
          and type(response.get("id")) is int and response["id"] == request_id
          and "error" not in response and isinstance(response.get("result"), dict),
          "JSON-RPCの版・ID・結果またはエラー")
    return response["result"]


def tool_body(result):
    content = result.get("content")
    check(result.get("isError", False) is False and isinstance(content, list)
          and len(content) == 1 and content[0].get("type") == "text", "MCPツールエラーまたはcontent形式")
    body = result.get("structuredContent")
    # Pythonの辞書比較ではtrueと1が等しいためJSON型を保って比較する。
    check(isinstance(body, dict)
          and json.dumps(json.loads(content[0]["text"]), sort_keys=True) == json.dumps(body, sort_keys=True),
          "textとstructuredContentの不一致")
    return body


def identity(body, observed):
    rows = body.get("rows")
    check(isinstance(rows, list) and len(rows) == 1, "接続先照合の行数")
    row = rows[0]
    check(row.get("db_name") == "nyanql_sqlserver_test" and row.get("login_name") == "nyanql_probe_login",
          "専用DB・専用ログインの不一致")
    check(type(row.get("session_id")) is int and row["session_id"] > 0, "セッション番号不正")
    check(re.fullmatch(r"[0-9]+(?:\.[0-9]+){2,3}", row["product_version"])
          and isinstance(row["edition"], str) and 0 < len(row["edition"]) <= 128
          and type(row["compatibility_level"]) is int and row["compatibility_level"] > 0, "製品情報不正")
    observed.update({k: row[k] for k in (*REFERENCE, "db_name", "login_name", "session_id")})
    observed["reference_differences"] = [k for k, v in REFERENCE.items() if row[k] != v]
    permission = row.get("can_view_connections")
    check(type(permission) is int and permission in (0, 1), "自セッション観測権限の判定失敗")
    if permission == 0:
        check("encryption" in body and body["encryption"] is None, "権限照合と応答が不整合")
        observed["encrypt_option"] = "直接観測未実施（DMV参照権限なし）"
    else:
        records = body.get("encryption")
        check(isinstance(records, list) and len(records) == 1 and type(records[0].get("session_id")) is int
              and records[0]["session_id"] == row["session_id"], "暗号化観測のセッション不一致")
        check(records[0].get("encrypt_option") == "TRUE", "encrypt_optionがTRUE以外")
        observed["encrypt_option"] = "TRUE"


def exercise(binary, fixtures, secret, observed):
    env = {"HOME": str(Path.home()), "GIN_MODE": "release"}
    if secret is not None:
        env[PASSWORD] = secret
    proc = subprocess.Popen([str(binary), "--config", str(fixtures / "config.json"),
                             "--api", str(fixtures / "api.json"), "--mcp-server", "t01"],
                            cwd=fixtures, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                            stderr=subprocess.DEVNULL)
    env.clear()
    try:
        signal.alarm(100)
        observed.update(pid=proc.pid, started=utc(), step="initialize（起動時接続・Ping後）")
        init = send(proc, "initialize", {"protocolVersion": PROTOCOL, "capabilities": {},
                    "clientInfo": {"name": "T01", "version": "1"}}, 1)
        check(init.get("protocolVersion") == PROTOCOL and init["serverInfo"].get("version") == VERSION,
              "MCPプロトコルまたはビルド版の不一致")
        observed["server_version"] = init["serverInfo"]["version"]
        observed["protocol"] = init["protocolVersion"]
        send(proc, "notifications/initialized", {})
        observed["step"] = "tools/list"
        names = sorted(tool["name"] for tool in send(proc, "tools/list", {}, 2)["tools"])
        check(names == ["connection_info", "select_one"], "試験ツール一覧の不一致")
        observed["tools"] = names
        for request_id, tool in enumerate(("select_one", "connection_info"), 3):
            observed["step"] = tool
            body = tool_body(send(proc, "tools/call", {"name": tool, "arguments": {}}, request_id))
            if tool == "select_one":
                check(json.dumps(body, sort_keys=True) == '{"rows": [{"ok": 1}]}', "SELECT 1の行・列・数値不一致")
                observed["select_rows"] = body["rows"]
            else:
                identity(body, observed)
        observed["step"] = "EOF終了"
        check(proc.poll() is None, "EOF前にプロセスが終了")
        proc.stdin.close()
        check(proc.wait(timeout=8) == 0, "EOF終了コード異常")
        check(not proc.stdout.read(1), "余分なMCP応答")
        observed["step"] = "完了"
    finally:
        signal.alarm(0)
        if proc.poll() is None:
            proc.kill()
            observed["forced_stop"] = True
        observed["exit_code"] = proc.wait(timeout=8)
        proc.stdout.close()
        proc.stdin.close()
        observed["ended"] = utc()


def interrupted(signum, frame):
    raise Failure("時間上限" if signum == signal.SIGALRM else "中断")


def main(root, manifest):
    os.umask(0o077)
    for sig in (signal.SIGALRM, signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, interrupted)
    target = Path(tempfile.mkdtemp(prefix="run-", dir=root)) / "result.json"
    report = {"test": "T01", "product": PRODUCT, "started": utc(), "expected_version": VERSION,
              "expected": {"select_rows": [{"ok": 1}], "db_name": "nyanql_sqlserver_test",
                           "login_name": "nyanql_probe_login", "exit_code": 0,
                           "encrypted_connection": True, "trust_server_certificate": False},
              "reference": REFERENCE, "platform": platform.system(), "arch": platform.machine(),
              "os_version": platform.mac_ver()[0], "driver": "go-mssqldb v1.12.0", "runs": []}
    secret = None
    try:
        check((report["platform"], report["arch"]) == ("Darwin", "arm64"), "macOS ARM64が必要")
        hashes = verify(root, manifest)
        check(hashlib.sha256(Path(__file__).read_bytes()).hexdigest() == hashes["fixtures/t01.py"],
              "実行スクリプトと試験資材の不一致")
        report["sha256"] = hashes
        check(os.access(root / BINARY, os.X_OK), "本体の実行権限")
        ca = Path.home() / ".config/nyanql-probe/ca.pem"
        ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT).load_verify_locations(cafile=str(ca))
        with warnings.catch_warnings():
            warnings.simplefilter("error", getpass.GetPassWarning)
            signal.alarm(120)
            secret = getpass.getpass("専用ログインのパスワード（非表示）: ")
            signal.alarm(0)
        check(bool(secret), "空のパスワード")
        for _ in range(2):
            check(verify(root, manifest) == hashes, "起動間の資材不一致")
            run = {}
            report["runs"].append(run)
            exercise(root / BINARY, root / "fixtures", secret, run)
        report["status"] = "PASS"
    except Failure as error:
        report.update(status="FAIL", reason=str(error))
    except Exception as error:
        # 応答原文・ドライバ例外・入力値は結果や端末へ出さない。
        report.update(status="FAIL", reason=type(error).__name__)
    finally:
        signal.alarm(0)
        report["ended"] = utc()
        if secret and any(secret in str(run.get("edition", "")) for run in report["runs"]):
            for run in report["runs"]:
                run.pop("edition", None)
        secret = None
        target.write_text(json.dumps(report, ensure_ascii=False, indent=2) + "\n")
    for index, run in enumerate(report["runs"], start=1):
        if run.get("reference_differences"):
            print(f"{index}回目の参考値との差異", ", ".join(run["reference_differences"]))
    print("T01", report["status"], report.get("reason", ""), target)
    return int(report["status"] != "PASS")


if __name__ == "__main__":
    sys.exit(main(Path(sys.argv[1]).resolve(), Path(sys.argv[2]).resolve()))
