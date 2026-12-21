"""固定Mac候補と一時SQLiteでBのJS・応答検査・先行書込み取消しを予行する。"""
import contextlib
import json
import platform
import secrets
import selectors
import sqlite3
import subprocess
import tempfile
import time
from pathlib import Path

import suite as s


def rehearse():
    s.require((platform.system(), platform.machine()) == ("Darwin", "arm64"), "対象OS・CPU")
    s.verify()
    with tempfile.TemporaryDirectory(prefix="t08-sqlite-") as tmp:
        work = Path(tmp)
        token = secrets.token_hex(16)
        items, gate = ("[##nyanql_t08_" + token + "_" + side + "]" for side in ("items", "gate"))
        s.fixtures(work, token)
        path = work / "local.sqlite"
        cfg = {"DBType": "sqlite", "DBName": str(path), "MaxOpenConnections": 1, "MaxIdleConnections": 1,
               "log": {"Level": "debug", "EnableLogging": False}}
        (work / "config.json").write_text(json.dumps(cfg))
        with contextlib.closing(sqlite3.connect(path, isolation_level=None)) as observer:
            observer.execute("CREATE TABLE " + items + "(id INTEGER PRIMARY KEY,label TEXT NOT NULL)")
            observer.executemany("INSERT INTO " + items + " VALUES (?,?)", s.offline.SEED)
            observer.execute("CREATE TABLE " + gate + "(id INTEGER PRIMARY KEY,label TEXT NOT NULL)")
            observer.execute("INSERT INTO " + gate + " VALUES (1,'制御')")
            ids = {side: observer.execute("SELECT rootpage FROM sqlite_master WHERE name=?", (name[1:-1],)).fetchone()[0]
                   for side, name in (("items", items), ("gate", gate))}
            s.write_sql(work, token, ids)
            for name in ("lookup.sql", "first.sql", "second.sql", "target.sql", "nowait.sql"):
                table = gate[1:-1] if name in ("target.sql", "nowait.sql") else items[1:-1]
                field = "OBJECT_ID(N'tempdb.." + table + "',N'U')"
                path_sql = work / name
                source = path_sql.read_text()
                s.require(source.count(field) == 1, "所有ID照合")
                source = source.replace(field, "(SELECT rootpage FROM sqlite_master WHERE name='" + table + "')")
                path_sql.write_text(source.replace(" WITH (READCOMMITTEDLOCK,NOWAIT)", "").replace(" WITH (READCOMMITTEDLOCK)", ""))
            # SQL Serverの状態関数はSQLiteで観測できない。以下の4値は予行専用。
            (work / "health.sql").write_text("SELECT 19 AS spid,1 AS depth,1 AS state,-1 AS lock_wait")
            unlocked = (work / "target.sql").read_text()
            cmd = [str(s.b.ROOT / s.a.BINARY), "--config", str(work / "config.json"), "--api", str(work / "api.json"), "--mcp-server", "t08"]
            with selectors.DefaultSelector() as io, subprocess.Popen(cmd, cwd=work, env={"HOME": tmp, "GIN_MODE": "release"},
                    stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True) as child:
                try:
                    session = s.t05.Session(child, io)
                    markers = s.offline.MARKERS
                    init = session.request(s.a.INIT, markers, 8)
                    s.require(init["serverInfo"]["version"] == s.a.VERSION, "候補識別")
                    session.send(s.b.request("notifications/initialized"))
                    session.logs(markers)
                    report = {"runs": []}
                    expected = s.offline.SEED
                    def snapshot():
                        s.same(observer.execute("SELECT id,label FROM " + items + " ORDER BY id LIMIT 9").fetchall(),
                               expected, "独立接続の確定行")
                    for tool, lane in s.offline.STEPS:
                        snapshot()
                        def check_a(reply, logs, row):
                            if lane == "duplicate":
                                s.same(reply, s.t05.ERROR, "SQLite重複時の共通応答")
                                s.require(len(logs) == 2 and logs[-1].get("message") == "cause-unknown", "2627の誤認防止")
                                s.same([logs[0].get(k) for k in ("msg", "file", "rows_affected")],
                                       ["sql_mutation_completed", str(work / "first.sql"), 1], "先行INSERT")
                            else:
                                s.offline.check_step(reply, logs, tool, lane, work)
                        s.invoke(session, report, "SQLite-A", tool, {"lane": lane}, markers, check_a, 8)
                        if lane == "good":
                            expected = s.offline.SAVED
                        snapshot()

                    for step in ("before", "nowait_before", "deadline", "recover", "after"):
                        target = work / "target.sql"
                        if step == "deadline":
                            target.write_text("SELECT missing_synthetic_column FROM " + gate)
                        elif step == "after":
                            target.write_text(unlocked)
                        def check(reply, logs, row):
                            if step == "deadline":
                                s.same(reply, s.t05.ERROR, "SQLite異常の共通応答")
                                s.same(s.progress(logs, row, 21), ["prior-one", "enter-target", "cause-unknown"], "SQLite異常の区別")
                            else:
                                s.check_b(reply, logs, step, row, 21)
                        s.invoke(session, report, "SQLite", "deadline_case", {"step": step, "observer_spid": 21}, markers, check, 8)
                        s.same(observer.execute("SELECT id,label FROM " + items + " ORDER BY id LIMIT 9").fetchall(),
                               s.offline.SAVED, "先行51の取消し・8行維持")
                    child.stdin.close()
                    deadline = time.monotonic() + 8
                    while io.get_map():
                        session.pump(deadline)
                    s.require(child.wait(timeout=8) == 0 and not session.pending, "EOF終了")
                    s.same([e.get("msg") for e in session.logs(markers)], ["mcp_stdio_stopped"], "停止")
                finally:
                    if child.poll() is None:
                        child.kill()
                    child.wait()
    s.require(not work.exists(), "一時資材回収")
    print("T08-A・B SQLite予行　Aの10要求・20観測、Bの5要求・5観測、先行51の取消し・確定8行・EOF終了0・回収")


if __name__ == "__main__":
    rehearse()
