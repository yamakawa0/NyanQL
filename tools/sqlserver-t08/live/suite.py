"""T08-A補完とT08-B。MCP要求は1回だけ送り、判定と確定行の観測を分ける。"""
from datetime import datetime
import json
import re
import shutil
import sys
import time
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent))
import offline

a, b, t07, output, t05 = offline.a, offline.b, offline.t07, offline.output, offline.t05
require, same = a.require, t05.same
from control import Observer, build

WATCH = 65
FILES = ("control.py", "suite.py", "run_live.py", "test_live.py", "test_ab_review.py", "run_mac.sh", "rehearse.py", "observer/main.go",
         "observer/main_test.go", "deadline.js", "write.js", "target.sql", "nowait.sql", "health.sql")


def verify():
    report = t07.verify()
    root = t07.ROOT
    for manifest, paths in [
        (HERE.parent / "assets.sha256", None),
        (HERE / "assets.sha256", [HERE / f for f in FILES] + [HERE.parent / "assets.sha256", root / "stage04_t08_deadline_test.go"]),
    ]:
        entries = [line.split("  ", 1) for line in manifest.read_text().splitlines()]
        if paths is None:
            require(a.digest(manifest) == "e5d0b8e8fd952d5f6e76bf78955b4f610719e669550516e75ce2e4586dfa9d19", "受理済みT08-A一覧")
            paths = [root / name for _, name in entries]
        actual = {str(p.relative_to(root)): a.digest(p) for p in paths}
        require(len(entries) == len(actual) and actual == {name: h for h, name in entries}, "T08資材SHA-256")
    return {**report, "t08_a_manifest": a.digest(HERE.parent / "assets.sha256"), "t08_ab_manifest": a.digest(HERE / "assets.sha256")}


def write_sql(work, token, ids):
    """同一文内で所有IDを照合する。作表前はNULLに固定して行を対象にできなくする。"""
    require(re.fullmatch("[a-f0-9]{32}", token), "表識別子")
    tables = {s: "[##nyanql_t08_" + token + "_" + s + "]" for s in ("items", "gate")}
    guards = {}
    for side in tables:
        ident = ids.get(side)
        require(ident is None or type(ident) is int and -2**31 <= ident < 2**31 and ident != 0, "所有ID")
        guards[side] = "OBJECT_ID(N'tempdb.." + tables[side][1:-1] + "',N'U')=" + ("NULL" if ident is None else str(ident))
    for name in ("lookup.sql", "first.sql", "second.sql"):
        source = (HERE.parent / name).read_text()
        require(source.count("t08_items") == 1, "Aの所有表参照")
        source = source.strip().replace("t08_items", tables["items"])
        if name == "lookup.sql":
            require(source.count(" ORDER BY ") == 1, "検索順序")
            source = source.replace(" ORDER BY ", " AND " + guards["items"] + " ORDER BY ")
        else:
            head, sep, values = source.partition(" VALUES (")
            require(sep and values.endswith(")"), "INSERT原本")
            source = head + " SELECT " + values[:-1] + " WHERE " + guards["items"]
        (work / name).write_text(source + "\n")
    for name in ("target.sql", "nowait.sql"):
        source = (HERE / name).read_text()
        require(source.count("[T08_GATE]") == 1, "Bの所有表参照")
        (work / name).write_text(source.strip().replace("[T08_GATE]", tables["gate"]) + " AND " + guards["gate"] + "\n")


def fixtures(work, token):
    write_sql(work, token, {})
    for parent, names in [(HERE.parent, ("read.js", "gate.sql")), (HERE, ("write.js", "deadline.js", "health.sql")),
                          (a.T01, ("connection-info.js", "connection-info.sql", "encryption.sql"))]:
        for name in names:
            shutil.copyfile(parent / name, work / name)
    api = a.read_json((HERE.parent / "api.json").read_bytes())
    api[t07.t03.IDENTITY] = {"script": "connection-info.js"}
    api["deadline_case"] = {"script": "deadline.js"}
    tools = api["t08"]["tools"]
    tools.extend((t07.t03.IDENTITY, "deadline_case"))
    (work / "api.json").write_text(json.dumps(api))
    cfg = dict(DBType="sqlserver", DBHost="127.0.0.1", DBPort="11433", DBName=b.DB, DBUser=t07.t03.LOGIN,
               DBPasswordEnv=b.PASSWORD, DBCAFile=str(t07.CA), DBTrustServerCertificate=False,
               MaxOpenConnections=1, MaxIdleConnections=1, log={"EnableLogging": False, "Level": "debug"})
    (work / "config.json").write_text(json.dumps(cfg))
    return tools


def handshake(session, obs, tools, private, markers, report):
    report["phase"] = "製品初期化"
    init = session.request(a.INIT, markers, 45)
    require(init.get("protocolVersion") == output.PROTOCOL and init.get("serverInfo", {}).get("name") == "t08"
            and init["serverInfo"].get("version") == a.VERSION and isinstance(init.get("capabilities", {}).get("tools"), dict), "MCP初期化")
    session.send(b.request("notifications/initialized"))
    t05.check_tools(session.request(b.request("tools/list", 2), markers, 12), tools)
    logs = session.logs(markers)
    same([e.get("msg") for e in logs], ["starting", "config_loaded", "api_config_loaded", "mcp_stdio_starting"], "起動ログ")
    require(logs[0].get("go_version") == "go1.27.4" and logs[0].get("binary_version") == a.VERSION, "ビルド識別")
    report.update(initialized=True, tools_list=True, phase="製品接続先")
    body = output.tool_body(session.request(b.request("tools/call", 3, name=t07.t03.IDENTITY, arguments={}), private, 45))
    output.identity(body, b.DB, t07.t03.LOGIN, report)
    spid = body["rows"][0]["session_id"]
    require(spid != report["observer_session"] and not session.logs(markers), "両接続の照合")
    report["product_session"] = spid
    obs.request(f"authorize {spid}")


def check_rows(obs, expected, record, field):
    found = obs.request("rows")["rows"]
    require(type(found) is list and len(found) <= 9, "観測上限")
    actual = record[field] = {"count": len(found), "exact": len(found) < 9, "matches": False}
    for key in (41, 51):
        present = any(type(pair) is list and len(pair) == 2 and pair[0] == key for pair in found)
        actual["id_" + str(key)] = present if present or actual["exact"] else None
    same(found, expected, "独立観測の確定行")
    actual["matches"] = True


def progress(logs, row, observer_spid):
    allowed = {"prior-one", "sql-deadline", "cause-unknown", "server-lock-timeout",
               "other-server-error", "connection-timeout", "network-error", "sql-canceled"}
    result = row["progress"] = []
    for e in logs:
        message = e.get("message")
        require(e.get("level") == "DEBUG" and e.get("msg") == "script_console" and type(message) is str, "未知の進捗ログ")
        match = re.fullmatch(r"enter-target/([1-9][0-9]{0,4})", message)
        if match:
            spid = int(match[1])
            require(type(observer_spid) is int and 1 <= observer_spid <= 32767
                    and spid <= 32767 and spid != observer_spid, "期限試験SPID")
            require(result == ["prior-one"], "対象SQLの進捗順")
            row.update(session=spid, depth=1, state=1, lock_wait=-1, health_match=True)
            message = "enter-target"
        else:
            require(message in allowed, "未知の進捗ログ")
        result.append(message)
    return result


def check_b(reply, logs, step, row, observer_spid):
    marks = progress(logs, row, observer_spid)
    if step in ("nowait", "deadline"):
        same(reply, t05.ERROR, "期待した共通エラー以外・部分成功")
        want = ["server-lock-timeout"] if step == "nowait" else ["prior-one", "enter-target", "sql-deadline"]
        same(marks, want, "対象SQLの期待原因未確認")
        if step == "deadline":
            try:
                entered, failed = (datetime.fromisoformat(logs[i]["time"]) for i in (1, 2))
                require(entered.utcoffset() is not None and failed.utcoffset() is not None, "製品進捗時刻")
                row["target_seconds"] = (failed-entered).total_seconds()
            except (KeyError, TypeError, ValueError):
                raise a.Failure("製品進捗時刻") from None
            require(25 <= row["target_seconds"] <= row["elapsed_seconds"] + 0.1, "対象SQLの待機時間未確認")
            require(29.5 <= row["elapsed_seconds"] < WATCH, "製品期限と監視期限の区別")
        row.update(cause_match=True)
    else:
        same(marks, [], "正常時の進捗")
        body = output.tool_body(reply)
        if step == "recover":
            values = body.get("health")
            require(type(values) is list and len(values) == 1 and type(values[0]) is dict, "回復結果")
            spid = values[0].get("spid")
            require(type(spid) is int and 0 < spid <= 32767 and spid != observer_spid, "回復SPID")
            same(body, {"health": [{"spid": spid, "depth": 1, "state": 1, "lock_wait": -1}]}, "回復の共有Tx")
            row.update(session=spid, depth=1, state=1)
        else:
            same(body, {"rows": [{"id": 1, "label": "制御"}]}, "対象行の正常対照")


def invoke(session, report, section, tool, args, markers, validate, timeout, before=None):
    number = 4 + len(report["runs"])
    step = args["step"] if "step" in args else args["lane"]
    report[section] = "進行中"
    report["phase"] = section + "/" + step
    row = {"section": section, "step": step, "id": number, "started": a.now(), "status": "FAIL",
           "send_state": "未送信", "response_received": False}
    report["runs"].append(row)
    session.mutation_row = row
    start = time.monotonic()
    try:
        if before:
            report["phase"] += "/事前観測"
            before(row)
            report["phase"] = section + "/" + step
            start = time.monotonic()
        reply = session.request_limit(b.request("tools/call", number, name=tool, arguments=args), markers, timeout)
        row.update(response_received=True, elapsed_seconds=round(time.monotonic()-start, 4))
        if reply.get("isError") is True and reply == t05.ERROR:
            a.inspect_private(json.dumps(reply), markers)
        else:
            a.inspect_json(reply, markers)
        validate(reply, session.logs(markers), row)
        row["status"] = "PASS"
        return row
    except BaseException as exc:
        report[section] = "FAIL"
        row["first_failure"] = t05.failure(exc)
        raise
    finally:
        row.update(ended=a.now())
        row.setdefault("elapsed_seconds", round(time.monotonic()-start, 4))
        session.mutation_row = None


def sequence(session, obs, work, markers, report):
    expected = offline.SEED
    for tool, lane in offline.STEPS:
        after = offline.SAVED if lane == "good" else expected

        def check(reply, logs, row):
            if lane == "duplicate":
                same(reply, t05.ERROR, "主キー違反の共通エラー")
                require(len(logs) == 2, "主キー違反の進捗数")
                first, second = logs
                same([first.get(k) for k in ("level", "msg", "api", "file", "rows_affected")],
                     ["DEBUG", "sql_mutation_completed", "pair", str(work / "first.sql"), 1], "先行INSERT")
                same([second.get(k) for k in ("level", "msg", "message")],
                     ["DEBUG", "script_console", "t08-sqlserver-duplicate"], "主キー違反の期待原因未確認")
                row.update(first_affected=1, cause_match=True)
            else:
                offline.check_step(reply, logs, tool, lane, work)
            row["response_match"] = True
            report["phase"] += "/事後観測"
            check_rows(obs, after, row, "post")

        invoke(session, report, "A", tool, {"lane": lane}, markers, check, 45,
               before=lambda row: check_rows(obs, expected, row, "pre"))
        expected = after
    report["A"] = "PASS"
    for step in ("before", "nowait_before", "nowait", "deadline", "recover", "after"):
        if step == "nowait":
            report["phase"] = "B/ロック取得"
            obs.request("lock")
        if step in ("deadline", "recover", "after"):
            report["phase"] = "B/" + step + "/制御Tx照合"
            obs.request("held")
        if step == "after":
            report["phase"] = "B/ロック解放"
            obs.request("release")
        invoke(session, report, "B", "deadline_case", {"step": step, "observer_spid": report["observer_session"]}, markers,
               lambda r, logs, row: check_b(r, logs, step, row, report["observer_session"]),
               WATCH if step == "deadline" else 12)
    report["phase"] = "B/先行行の取消し・最終集合"
    check_rows(obs, offline.SAVED, report, "final")
    report["B"] = "PASS"
