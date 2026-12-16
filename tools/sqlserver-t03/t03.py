"""固定した配布候補の内部SQL APIをMCP stdioから試験する。offlineは一時DuckDBだけを使う。"""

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
sys.path.insert(0, str(HERE.parent / "sqlserver-t02"))
import live_b as b
import b_output
import run as a

require = a.require
CASES = tuple(f"t03_{n:02}" for n in range(1, 8))
CONTROL = "t03_07_control"
LOGIN = "nyanql_probe_login"
IDENTITY = "connection_info"
ASSETS = [
    "sqlserver-t03/t03.py", "sqlserver-t03/test_t03.py", "sqlserver-t03/expected.json",
    *("sqlserver-t03/sql/" + case + ".sql" for case in CASES),
    *("sqlserver-t02/" + name for name in ("live_b.py", "b_output.py", "run.py", "peer.py")),
    *("sqlserver-t01/" + name for name in ("t01.py", "bundle.sha256", "connection-info.js",
                                           "connection-info.sql", "encryption.sql")),
]


def verify(root):
    manifest = HERE / "assets.sha256"
    actual = {name: a.digest(HERE.parent / name) for name in ASSETS}
    entries = [line.split("  ", 1) for line in manifest.read_text().splitlines()]
    require(len(entries) == len(actual) and {name: value for value, name in entries} == actual, "資材SHA-256")
    return {"assets_manifest_sha256": a.digest(manifest), "candidate_sha256": b.verify(root)}


def fixtures(work, mode):
    live = mode == "live"
    require(live or mode == "offline", "モード")
    definitions = {}
    tools = [*CASES[:-1], CONTROL, CASES[-1]]
    for case in CASES:
        sql = (HERE / "sql" / (case + ".sql")).read_text()
        if not live and case == "t03_06":
            require(sql.startswith("SELECT TOP (2) ") and sql.endswith(";\n"), "TOP予行資材")
            sql = sql.replace("SELECT TOP (2) ", "SELECT ", 1)[:-2] + "\nLIMIT 2;\n"
        (work / (case + ".sql")).write_text(sql)
        # 公開する各ツールから呼べるのは対応する固定SQL APIだけ。応答・引数を利用者が差し替える入口は作らない。
        target = "sql_" + case
        definitions[target] = {"sql": [case + ".sql"]}
        for tool_name in ([CONTROL, case] if case == "t03_07" else [case]):
            arguments = {"api": target}
            if case == "t03_07":
                arguments["minimum"] = 19 if tool_name == CONTROL else 20
            (work / (tool_name + ".js")).write_text("nyanCallMe(" + json.dumps(arguments) + ");\n")
            definitions[tool_name] = {"script": tool_name + ".js"}

    config = {"log": {"EnableLogging": False, "Level": "info"}}
    if live:
        for name in ("connection-info.js", "connection-info.sql", "encryption.sql"):
            shutil.copyfile(a.T01 / name, work / name)
        definitions[IDENTITY] = {"script": "connection-info.js"}
        tools.insert(0, IDENTITY)
        config.update(DBType="sqlserver", DBHost="127.0.0.1", DBPort="11433", DBName=b.DB, DBUser=LOGIN,
                      DBPasswordEnv=b.PASSWORD, DBCAFile=str(Path.home() / ".config/nyanql-probe/ca.pem"),
                      DBTrustServerCertificate=False, MaxOpenConnections=2, MaxIdleConnections=2)
    else:
        config.update(DBType="duckdb", DBName=str(work / "offline.duckdb"))
    definitions["t03"] = {"type": "mcp", "transport": "stdio", "tools": tools}
    (work / "config.json").write_text(json.dumps(config))
    (work / "api.json").write_text(json.dumps(definitions))
    return tools


def check_result(body, expected, row):
    require(isinstance(body, dict) and set(body) == {"success", "status", "result"}
            and body["success"] is True and type(body["status"]) is int and body["status"] == 200, "SQL API応答")
    rows = body["result"]
    require(isinstance(rows, list), "結果が配列ではない")
    row["actual_count"] = len(rows)
    require(len(rows) == len(expected), "行数")
    for got, want in zip(rows, expected):
        require(isinstance(got, dict) and got.keys() == want.keys(), "列名")
    # 真偽値と整数を区別し、同じ行集合の並べ替えも個別に診断する。
    actual_order = [json.dumps(r, sort_keys=True) for r in rows]
    wanted_order = [json.dumps(r, sort_keys=True) for r in expected]
    if actual_order == wanted_order:
        return
    if sorted(actual_order) == sorted(wanted_order):
        raise a.Failure("行順序")
    for got, want in zip(rows, expected):
        require(all(type(got[key]) is type(value) for key, value in want.items()), "JSON型")
    raise a.Failure("値")


class Stdio:
    """1要求ずつ送信し、stdoutとstderrを同時に上限付きで読む。"""

    def __init__(self, child, io):
        self.child = child
        self.io = io
        self.pending = bytearray()
        self.errors = bytearray()
        self.stdout_size = 0
        for stream in (child.stdout, child.stderr):
            io.register(stream, selectors.EVENT_READ)

    def pump(self, deadline):
        ready = self.io.select(max(0, deadline - time.monotonic()))
        require(ready and time.monotonic() < deadline, "時間上限")
        for key, _ in ready:
            chunk = os.read(key.fd, 16384)
            if not chunk:
                self.io.unregister(key.fileobj)
            elif key.fileobj is self.child.stderr:
                require(len(self.errors) + len(chunk) <= a.MAX_STREAM_BYTES, "stderr上限")
                self.errors.extend(chunk)
            else:
                self.stdout_size += len(chunk)
                require(self.stdout_size <= a.MAX_STREAM_BYTES, "stdout上限")
                self.pending.extend(chunk)

    def send(self, message):
        self.child.stdin.write(json.dumps(message).encode() + b"\n")
        self.child.stdin.flush()

    def request(self, message, markers, timeout):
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
        a.inspect_json(reply, markers)
        require(isinstance(reply, dict) and set(reply) == {"jsonrpc", "id", "result"}
                and reply["jsonrpc"] == "2.0" and type(reply["id"]) is int and reply["id"] == message["id"]
                and isinstance(reply["result"], dict), "JSON-RPC応答")
        return reply["result"]

    def finish(self, markers):
        require(self.child.poll() is None, "EOF前終了")
        self.child.stdin.close()
        deadline = time.monotonic() + 8
        while self.io.get_map():
            self.pump(deadline)
        require(not self.pending, "余分な応答")
        self.child.wait(timeout=max(0, deadline - time.monotonic()))
        b_output.check_logs(bytes(self.errors), "info", False, markers)
        require(self.child.returncode == 0, "製品終了コード")


def exchange(command, work, env, mode, secret, tools, oracle, report, timeout=45):
    private = [b.PASSWORD] + ([secret] if secret else [])
    markers = [*private, b.DB, LOGIN]
    report.update(phase="起動・初期化", forced=False, reaped=False)
    with selectors.DefaultSelector() as io, subprocess.Popen(
            command, cwd=work, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            start_new_session=True) as child:
        try:
            report["pid"] = child.pid
            session = Stdio(child, io)
            init = session.request(a.INIT, markers, timeout)
            require(init.get("protocolVersion") == b_output.PROTOCOL
                    and isinstance(init.get("serverInfo"), dict) and init["serverInfo"].get("name") == "t03"
                    and init["serverInfo"].get("version") == a.VERSION
                    and isinstance(init.get("capabilities"), dict)
                    and isinstance(init["capabilities"].get("tools"), dict), "MCP初期化")
            session.send(b.request("notifications/initialized"))
            report["phase"] = "ツール一覧"
            listed = session.request(b.request("tools/list", 2), markers, timeout).get("tools")
            require(isinstance(listed, list) and len(listed) == len(tools)
                    and all(isinstance(t, dict) and isinstance(t.get("name"), str) for t in listed)
                    and {t["name"] for t in listed} == set(tools), "ツール一覧")
            for number, name in enumerate(tools, 3):
                report["phase"] = name
                row = {"id": name, "started": a.now(), "status": "FAIL"}
                if mode == "offline" and name == "t03_06":
                    row["sql_variant"] = "DuckDB LIMIT"
                if name in oracle:
                    row["expected_count"] = len(oracle[name])
                report["runs"].append(row)
                try:
                    identity = mode == "live" and name == IDENTITY
                    message = b.request("tools/call", number, name=name, arguments={})
                    body = b_output.tool_body(session.request(message, private if identity else markers, timeout))
                    if identity:
                        b_output.identity(body, b.DB, LOGIN, row)
                    else:
                        check_result(body, oracle[name], row)
                    row["status"] = "PASS"
                finally:
                    row["ended"] = a.now()
            report["phase"] = "EOF・ログ照合"
            session.finish(markers)
            report.update(eof_stop=True, privacy="PASS")
        finally:
            if child.poll() is None:
                child.kill()
                report["forced"] = True
            report.update(exit_code=child.wait(), reaped=True)


def run(mode, root, dest_parent):
    os.umask(0o077)
    dest = Path(tempfile.mkdtemp(prefix="t03-" + mode + "-", dir=dest_parent)) / "result.json"
    print("結果保存先", dest, flush=True)
    report = {"test": "T03", "mode": mode, "product": a.PRODUCT, "version": a.VERSION, "started": a.now(),
              "macos": platform.mac_ver()[0], "arch": platform.machine(), "status": "FAIL", "runs": [],
              "phase": "環境・同一性"}
    secret = None
    work = None
    try:
        require((platform.system(), platform.machine()) == ("Darwin", "arm64"), "対象OS・CPU")
        report.update(verify(root))
        oracle = a.read_json((HERE / "expected.json").read_bytes())
        require(isinstance(oracle, dict) and set(oracle) == {*CASES, CONTROL}, "期待値一覧")
        with tempfile.TemporaryDirectory(prefix="nyanql-t03-fixtures-") as directory:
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
            command = [str(root / a.BINARY), "--config", str(work / "config.json"),
                       "--api", str(work / "api.json"), "--mcp-server", "t03"]
            exchange(command, work, env, mode, secret, tools, oracle, report)
        report.update(status="PASS", phase="完了")
    except a.Failure as err:
        report["reason"] = str(err)  # 検査器の固定分類のみ
    except KeyboardInterrupt:
        report["reason"] = "中断"
    except (TimeoutError, subprocess.TimeoutExpired):
        report["reason"] = "時間上限"
    except Exception:
        report["reason"] = "実行環境・通信・資材"
    report.update(ended=a.now(), fixtures_removed=work is None or not work.exists())
    return 0 if b.save(dest, report, [secret] if secret else []) and report["status"] == "PASS" else 1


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
