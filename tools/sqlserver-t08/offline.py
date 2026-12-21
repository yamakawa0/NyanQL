"""固定Mac候補をstdioと一時SQLiteだけで確認する。liveモードは持たない。"""
import contextlib
import json
import platform
import selectors
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import time
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / "sqlserver-t07"))
import t07

a, b, output, t05 = t07.a, t07.b, t07.output, t07.t05
MARKERS = ("t08-private-fixture", b.PASSWORD)
SEED = [(10, "左・山田'O"), (11, "左・山田'O"), (21, "右・佐藤'O"),
        (22, "右・佐藤'O"), (23, "右・佐藤'O"), (24, "右・佐藤'O")]
SAVED = SEED + [(31, "正常一"), (32, "正常二")]
# JSの入力配列やDBへの問合せから導出せず、返るべきキーと順序を固定する。
READ_EXPECTED = {
    "left": (1, [10], "左・山田'O"),
    "right": (2, [21, 22, 23], "右・佐藤'O"),
    "left_filter": (3, [10], "左・山田'O"),
    "right_filter": (4, [21, 22, 23], "右・佐藤'O"),
}
READS = [("read_case", lane) for lane in READ_EXPECTED]
STEPS = READS + [("write_case", "good"), ("write_case", "duplicate")] + READS


def check_step(reply, logs, tool, lane, work):
    if tool == "read_case":
        request_id, keys, label = READ_EXPECTED[lane]
        rows = [{"request_id": request_id, "id": key, "label": label} for key in keys]
        body = output.tool_body(reply)
        a.require(set(body) == {"lane", "direct", "nested"} and body["lane"] == lane, "JSの要求識別")
        t05.same(body["direct"], rows, "直接SQLの読取り応答")
        t05.same(body["nested"], rows, "子SQL APIの読取り応答")
        a.require(not logs, "読取りログ")
        return
    sql_files = ["first.sql"]
    if lane == "duplicate":
        t05.same(reply, t05.ERROR, "想定した共通エラー")
        a.require(logs and logs[-1].get("msg") == "script_console"
                  and logs[-1].get("level") == "DEBUG"
                  and logs[-1].get("message") == "t08-sqlite-duplicate", "SQLite制約違反分類")
        logs = logs[:-1]
    else:
        t05.same(output.tool_body(reply), {"success": True, "status": 200, "result": {}}, "書込み応答")
        sql_files.append("second.sql")
    actual = [(e.get("level"), e.get("msg"), e.get("api"), e.get("file"), e.get("rows_affected")) for e in logs]
    t05.same(actual, [("DEBUG", "sql_mutation_completed", "pair", str(work / name), 1)
                      for name in sql_files], "書込み進捗")


def check_rows(reader, expected):
    rows = reader.execute("SELECT id,label FROM t08_items ORDER BY id LIMIT ?", (len(expected) + 1,)).fetchall()
    t05.same(rows, expected, "独立接続の確定行")


def drive(child, io, reader, work):
    session = t05.Session(child, io)
    init = session.request(a.INIT, MARKERS, 8)
    a.require(init.get("protocolVersion") == output.PROTOCOL and init.get("serverInfo", {}).get("name") == "t08"
              and init["serverInfo"].get("version") == a.VERSION and isinstance(init.get("capabilities", {}).get("tools"), dict),
              "MCP初期化")
    session.send(b.request("notifications/initialized"))
    t05.check_tools(session.request(b.request("tools/list", 2), MARKERS, 8), ["read_case", "write_case"])
    logs = session.logs(MARKERS)
    t05.same([e.get("msg") for e in logs], ["starting", "config_loaded", "api_config_loaded", "mcp_stdio_starting"], "起動ログ")
    a.require(logs[0].get("go_version") == "go1.27.4" and logs[0].get("binary_version") == a.VERSION, "候補の版")
    committed = SEED
    for number, (tool, lane) in enumerate(STEPS, 3):
        check_rows(reader, committed)
        msg = b.request("tools/call", number, name=tool, arguments={"lane": lane})
        reply = session.request_limit(msg, MARKERS, 8)
        check_step(reply, session.logs(MARKERS), tool, lane, work)
        if lane == "good":
            committed = SAVED
        check_rows(reader, committed)
    a.require(child.poll() is None, "EOF前終了")
    child.stdin.close()
    deadline = time.monotonic() + 8
    while io.get_map():
        session.pump(deadline)
    child.wait(timeout=max(0, deadline - time.monotonic()))
    a.require(child.returncode == 0 and not session.pending, "EOF・余分な応答")
    t05.same([e.get("msg") for e in session.logs(MARKERS)], ["mcp_stdio_stopped"], "停止ログ")


def run_candidate(args, work, reader):
    with selectors.DefaultSelector() as io, subprocess.Popen(
            args, cwd=work, env={"HOME": str(work), "GIN_MODE": "release"}, stdin=subprocess.PIPE,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True) as child:
        try:
            drive(child, io, reader, work)
        finally:
            if child.poll() is None:
                child.kill()
            child.wait()


def rehearse():
    a.require((platform.system(), platform.machine()) == ("Darwin", "arm64"), "対象OS・CPU")
    hashes = t07.verify()
    a.require(hashes["t07_manifest_sha256"] == "426efb792824ebc03e9c6878e47e543be69c90ba54bd72cc8e8c6df766a75c39", "T07資材")
    manifest = HERE / "assets.sha256"
    fixtures = ("api.json", "read.js", "write.js", "lookup.sql", "gate.sql", "first.sql", "second.sql")
    files = [HERE / name for name in (*fixtures, "offline.py", "test_offline.py", "check_faults.py",
                                       "check_http_faults.py", "check_lookup_faults.py")]
    root = HERE.parents[1]
    files.extend((root / "stage04_t08_test.go", t07.HERE / "assets.sha256"))
    entries = [line.split("  ", 1) for line in manifest.read_text().splitlines()]
    actual = {str(path.relative_to(root)): a.digest(path) for path in files}
    a.require(len(entries) == len(actual) and {name: h for h, name in entries} == actual, "T08資材")
    with tempfile.TemporaryDirectory(prefix="nyanql-t08-offline-") as directory:
        work = Path(directory)
        for name in fixtures:
            shutil.copyfile(HERE / name, work / name)
        database = work / "offline.db"
        cfg = {"DBType": "sqlite", "DBName": str(database), "MaxOpenConnections": 2, "MaxIdleConnections": 2,
               "log": {"EnableLogging": False, "Level": "debug"}}
        (work / "config.json").write_text(json.dumps(cfg))
        with contextlib.closing(sqlite3.connect(database, isolation_level=None)) as reader:
            reader.execute("CREATE TABLE t08_items (id INTEGER PRIMARY KEY,label TEXT NOT NULL)")
            reader.executemany("INSERT INTO t08_items VALUES (?,?)", SEED)
            args = [str(b.ROOT / a.BINARY), "--config", str(work / "config.json"), "--api", str(work / "api.json"), "--mcp-server", "t08"]
            run_candidate(args, work, reader)
    a.require(not work.exists(), "一時資材の削除")
    print("T08-A SQLite予行成功　stdio逐次10要求・前後20観測・制約違反後の読取り4件・最終8行・EOF終了0・回収・一時資材削除")


if __name__ == "__main__":
    import signal

    def interrupt(signum, frame):
        raise KeyboardInterrupt

    for sig in (signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, interrupt)
    try:
        a.require(len(sys.argv) == 1, "引数不正")
        rehearse()
    except a.Failure as exc:
        sys.exit("T08-A停止　" + str(exc))
    except (Exception, KeyboardInterrupt):
        sys.exit("T08-A停止　環境・通信・終了処理")
