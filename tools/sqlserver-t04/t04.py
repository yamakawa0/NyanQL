"""T04の固定ケースを配布候補のstdioで順次照合する。"""

import json
import os
from pathlib import Path
import platform
import selectors
import shutil
import signal
import ssl
import subprocess
import sys
import tempfile
import time

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
sys.path.insert(0, str(HERE.parent / "sqlserver-t03"))
import t03

a, b, output = t03.a, t03.b, t03.b_output
require = a.require
TOOL = "two_way"


def verify(bundle):
    hashes = t03.verify(bundle)
    hashes["t03_manifest_sha256"] = hashes.pop("assets_manifest_sha256")
    manifest = HERE / "assets.sha256"
    files = [(ROOT / "stage04_t04_test.go"), t03.HERE / "assets.sha256",
             *(HERE / n for n in ("api.json", "cases.js", "expected.json", "t04.py", "test_t04.py")),
             *sorted((HERE / "sql").glob("*.sql"))]
    expected = [line.split("  ", 1) for line in manifest.read_text().splitlines()]
    actual = {str(p.relative_to(ROOT)): a.digest(p) for p in files}
    require(len(expected) == len(actual) and actual == {n: h for h, n in expected}, "T04資材SHA-256")
    return {**hashes, "assets_manifest_sha256": a.digest(manifest)}


def fixtures(work, mode):
    require(mode in ("live", "offline"), "モード")
    shutil.copytree(HERE / "sql", work / "sql")
    shutil.copyfile(HERE / "cases.js", work / "cases.js")
    api = json.loads((HERE / "api.json").read_text())
    tools = api["t04"]["tools"]
    config = {"log": {"EnableLogging": False, "Level": "info"}}
    if mode == "live":
        for name in ("connection-info.js", "connection-info.sql", "encryption.sql"):
            shutil.copyfile(a.T01 / name, work / name)
        api[t03.IDENTITY] = {"script": "connection-info.js"}
        tools.insert(0, t03.IDENTITY)
        config.update(DBType="sqlserver", DBName=b.DB, DBUser=t03.LOGIN, DBHost="127.0.0.1", DBPort="11433",
                      DBPasswordEnv=b.PASSWORD, DBCAFile=str(Path.home() / ".config/nyanql-probe/ca.pem"),
                      DBTrustServerCertificate=False, MaxOpenConnections=2, MaxIdleConnections=2)
    else:
        config.update(DBType="duckdb", DBName=str(work / "offline.duckdb"))
        quoted = work / "sql/quoted.sql"
        original = quoted.read_text()
        require(original.count("[b]]/*END*/]") == 2, "予行用引用識別子")
        nested = "/* 外側 /* 内側 */ /*fake*/1 /*END*/ */"
        require(original.count(nested) == 1, "予行用コメント")
        quoted.write_text(original.replace(nested, "/* DuckDB予行 */").replace("[b]]/*END*/]", '"b]/*END*/"'))
    (work / "api.json").write_text(json.dumps(api))
    (work / "config.json").write_text(json.dumps(config))
    return tools


class Stdio(t03.Stdio):
    def request_limit(self, message, markers, timeout):
        # T03の成功用検査はtextをJSONとして読む。上限試験では固定の平文1個だけを受け取る。
        deadline = time.monotonic() + timeout
        self.send(message)
        while b"\n" not in self.pending:
            require(self.child.stdout in self.io.get_map(), "応答欠落")
            require(len(self.pending) < a.MAX_EMBEDDED_BYTES, "応答上限")
            self.pump(deadline)
        require(len(self.pending) <= a.MAX_EMBEDDED_BYTES and self.pending.count(b"\n") == 1
                and self.pending.endswith(b"\n"), "応答フレーム")
        raw = bytes(self.pending)
        self.pending.clear()
        a.inspect_private(raw, markers)
        reply = a.read_json(raw)
        require(isinstance(reply, dict) and set(reply) == {"jsonrpc", "id", "result"}
                and reply["jsonrpc"] == "2.0" and type(reply["id"]) is int and reply["id"] == message["id"]
                and isinstance(reply["result"], dict), "JSON-RPC応答")
        a.inspect_private(json.dumps(reply, ensure_ascii=False), markers)
        return reply["result"]


def check_case(result, case, mode, row):
    if mode == "live" and "live_limit" in case:
        require(result == {"isError": True, "content": [{"type": "text", "text": "Tool execution failed"}]}
                and result["isError"] is True, "期待するMCPツールエラーと不一致")
        # 共通応答から原因は特定できない。原因と未送信は同一資材のGo計測と対応付ける。
        row.update(status="共通エラー応答一致", expected_arguments=case["live_limit"], cause="配布候補単独では未確定")
    else:
        row["expected_count"] = len(case["rows"])
        t03.check_result(output.tool_body(result), case["rows"], row)
        row["status"] = "PASS"


def drive(child, selector, mode, tools, cases, secret, report, timeout):
    session = Stdio(child, selector)
    private = [b.PASSWORD] + ([secret] if secret else [])
    markers = private + [b.DB, t03.LOGIN]
    init = session.request(a.INIT, markers, timeout)
    require(init.get("protocolVersion") == output.PROTOCOL and isinstance(init.get("serverInfo"), dict)
            and init["serverInfo"].get("name") == "t04" and init["serverInfo"].get("version") == a.VERSION
            and isinstance(init.get("capabilities"), dict) and isinstance(init["capabilities"].get("tools"), dict),
            "MCP初期化")
    report["initialized"] = True
    session.send(b.request("notifications/initialized"))
    report["phase"] = "tools/list"
    listed = session.request(b.request("tools/list", 2), markers, timeout).get("tools")
    require(isinstance(listed, list) and len(listed) == len(tools)
            and all(isinstance(item, dict) and isinstance(item.get("name"), str)
                    and isinstance(item.get("inputSchema"), dict) for item in listed)
            and {item["name"] for item in listed} == set(tools), "ツール一覧")
    report["tools_list"] = True
    if mode == "live":
        cases = [{"id": t03.IDENTITY}, *cases]
    for number, case in enumerate(cases, 3):
        ident = case["id"]
        report["phase"] = ident
        row = {"id": ident, "started": a.now(), "status": "FAIL"}
        report["runs"].append(row)
        identity = ident == t03.IDENTITY
        try:
            msg = b.request("tools/call", number, name=t03.IDENTITY if identity else TOOL,
                            arguments={} if identity else {"case_id": ident})
            if mode == "live" and "live_limit" in case:
                result = session.request_limit(msg, markers, timeout)
            else:
                result = session.request(msg, private if identity else markers, timeout)
            if identity:
                output.identity(output.tool_body(result), b.DB, t03.LOGIN, row)
                row["status"] = "PASS"
            else:
                check_case(result, case, mode, row)
        finally:
            row["ended"] = a.now()
    report["phase"] = "EOF・ログ照合"
    session.finish(markers)
    report.update(eof_stop=True, privacy="PASS")


def run(mode, bundle, parent, timeout=45):
    os.umask(0o077)
    dest = Path(tempfile.mkdtemp(prefix="t04-" + mode + "-", dir=parent)) / "result.json"
    print("結果保存先", dest, flush=True)
    report = {"test": "T04", "mode": mode, "product": a.PRODUCT, "version": a.VERSION,
              "macos": platform.mac_ver()[0], "arch": platform.machine(), "started": a.now(),
              "phase": "同一性", "runs": [], "status": "FAIL"}
    work = secret = None
    try:
        require((platform.system(), platform.machine()) == ("Darwin", "arm64"), "対象OS・CPU")
        report.update(verify(bundle))
        cases = a.read_json((HERE / "expected.json").read_bytes())
        with tempfile.TemporaryDirectory(prefix="nyanql-t04-") as directory:
            work = Path(directory)
            tools = fixtures(work, mode)
            env = {"HOME": directory, "GIN_MODE": "release"}
            if mode == "live":
                report["phase"] = "専用CA・非表示入力"
                require(sys.stdin.isatty() and sys.stderr.isatty(), "対話端末")
                ca = Path.home() / ".config/nyanql-probe/ca.pem"
                ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT).load_verify_locations(cafile=str(ca))
                secret = b.read_password()
                env[b.PASSWORD] = secret
            report.update(phase="起動・初期化", forced=False, reaped=False)
            command = [str(bundle / a.BINARY), "--config", str(work / "config.json"),
                       "--api", str(work / "api.json"), "--mcp-server", "t04"]
            with selectors.DefaultSelector() as io, subprocess.Popen(
                    command, cwd=work, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                    stderr=subprocess.PIPE, start_new_session=True) as child:
                try:
                    report["pid"] = child.pid
                    drive(child, io, mode, tools, cases, secret, report, timeout)
                finally:
                    if child.poll() is None:
                        child.kill()
                        report["forced"] = True
                    report.update(exit_code=child.wait(), reaped=True)
        report.update(status="completed", phase="完了")
    except a.Failure as err:
        report["reason"] = str(err)
    except KeyboardInterrupt:
        report["reason"] = "中断"
    except (TimeoutError, subprocess.TimeoutExpired):
        report["reason"] = "時間上限"
    except Exception:
        report["reason"] = "実行環境・通信・資材"
    report.update(ended=a.now(), fixtures_removed=work is None or not work.exists())
    return 0 if b.save(dest, report, [secret] if secret else []) and report["status"] == "completed" else 1


if __name__ == "__main__":
    def interrupt(signum, frame):
        raise KeyboardInterrupt
    for sig in (signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, interrupt)
    if sys.argv[1:] not in (["offline"], ["live"]):
        sys.exit("offline または live を1つ指定してください。")
    mode = sys.argv[1]
    try:
        sys.exit(run(mode, b.ROOT, b.ROOT if mode == "live" else tempfile.gettempdir()))
    except (Exception, KeyboardInterrupt):
        sys.exit("実行を停止しました。")
