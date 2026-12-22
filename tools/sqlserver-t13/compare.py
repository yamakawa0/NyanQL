"""T13-A。Mac固定候補と基準版のローカルファイルDB比較。書込み要求は再送しない。"""
import argparse
import base64
import contextlib
import json
import os
import platform
import selectors
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import time
from pathlib import Path

from plan import SEED, groups, rows, types_row
from verify import verify

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
sys.path.insert(0, str(HERE.parent / "sqlserver-t12"))
import offline as t12

a, b, require = t12.a, t12.b, t12.require
PRODUCT = "efb9386a678aeb4180381e5455aa9d9f6e10e0a8"
BASE = "f92cf355f44ee687e35422d23a89cde369c69414"
ZIP = "e1429144ebe29bbfb95edf59771b3f4378764146384adfe5416618a7cad3b832"
CANDIDATE = "d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02"
MODE = {"type": "string", "enum": ["", "checkOnly"], "description":
        "Run only paramCheck with checkOnly; do not execute the API body, outCheck, or Push. "
        "Omit or use an empty string for normal execution."}
SCHEMA = {"type": "object", "additionalProperties": False, "required": ["route", "op", "input"],
          "properties": {"route": {"type": "string"}, "op": {"type": "string"},
                         "input": {"type": "object"}, "nyan_mode": MODE}}


def encoded(value):
    return json.dumps(value, sort_keys=True, ensure_ascii=False, allow_nan=False, separators=(",", ":"))


def same(actual, expected, label):
    require(encoded(actual) == encoded(expected), label)


def assets(work, db):
    queries = json.loads((HERE / "sql.json").read_text())
    apis = {}
    for name, query in queries.items():
        file = name + ".sql"
        (work / file).write_text(query if isinstance(query, str) else query[db], encoding="utf-8")
        apis[name] = {"sql": [file]}
    apis.update(pair={"sql": ["insert_one.sql", "second.sql"]}, entry={"script": "cases.js", "paramCheck": "input.js"},
                t13={"type": "mcp", "transport": "stdio", "tools": ["entry"]})
    (work / "api.json").write_text(encoded(apis))
    for js in ("input.js", "cases.js"):
        shutil.copyfile(HERE / js, work / js)


def native(db):
    data = types_row(db)
    raw_blobs = {"ordinary": "ab", "empty_blob": "", "object_blob": '{"x":1}', "array_blob": "[1]",
                 "null_blob": "null", "broken_blob": "{bad"}
    native_types = dict.fromkeys(data, "string")
    for col, raw in raw_blobs.items():
        native_types[col] = "[]uint8"
        data[col] = base64.b64encode(raw.encode()).decode()
    native_types.update(missing="<nil>", zero_n="int64" if db == "sqlite" else "int32", whole="int64",
                        flag="bool", fraction="float64", precise="float64" if db == "sqlite" else "duckdb.Decimal",
                        stamp="time.Time")
    return native_types, data


def observe(observer, work, db, action, state):
    env = dict(os.environ, NYANQL_T13_ACTION=action, NYANQL_T13_DIR=str(work),
               NYANQL_T13_DRIVER="sqlite3" if db == "sqlite" else "duckdb")
    proc = subprocess.run([observer, "-test.run=^TestT13FileObservation$"], cwd=ROOT, env=env,
                          stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=20)
    lines = [line[8:] for line in proc.stdout.splitlines() if line.startswith(b"T13-OBS ")]
    require(proc.returncode == 0 and len(lines) == 1, "独立観測器の終了")
    observed = a.read_json(lines[0])
    types, data = native(db)
    same(observed, {"items": rows(state), "types": types, "data": data}, "独立接続の確定行・型・値")
    return observed["items"]


class Session(t12.t11.Session):
    """業務要求を最後まで送った後に観測した更新完了イベントだけを照合に渡す。"""

    @staticmethod
    def reject_unassigned(events):
        require(not any(e["msg"] == "sql_mutation_completed" for e in events), "更新完了ログの帰属不明")

    def send(self, message, deadline):
        self.reject_unassigned(self.events)
        super().send(message, deadline)

    def log_bytes(self, chunk):
        start = len(self.events)
        super().log_bytes(chunk)
        if self.mutation_row is None or self.mutation_row["send_state"] != "送信済み":
            self.reject_unassigned(self.events[start:])

    def logs(self):
        events = super().logs()
        if self.mutation_row is None:
            self.reject_unassigned(events)
        return events


def verdict(case, reply, events, work):
    # 許可した固定応答のみを結果に残す。DBの例外本文やログ原文は保存しない。
    if case.error:
        text = "Tool arguments did not match the input schema" if case.error == "input" else "Tool execution failed"
        same(reply, {"content": [{"type": "text", "text": text}], "isError": True}, "期待拒否")
        body = text
    else:
        body = t12.t11.t05.output.tool_body(reply)
        same(body, {"value": case.want}, "MCP固定期待値")
    mutations = [e for e in events if e["msg"] == "sql_mutation_completed"]
    counts = []
    require(len(mutations) == len(case.counts), "SQL実行順・件数")
    for event, (name, expected) in zip(mutations, case.counts):
        count = event.get("rows_affected")
        filename = name + ".sql"
        require(event.get("api") == case.op and event.get("level") == "DEBUG" and
                event.get("file") == str(work / filename) and type(count) is int and count == expected,
                "SQL実行順・件数")
        counts.append({"api": event["api"], "file": filename, "rows_affected": count})
    markers = [e["message"] for e in events if e["msg"] == "script_console"]
    same(markers, case.markers, "先行実行・原因")
    if case.markers and counts:
        sequence = [e["msg"] for e in events if e["msg"] in ("script_console", "sql_mutation_completed")]
        same(sequence, ["sql_mutation_completed"] * len(counts) + ["script_console"] * len(markers), "先行SQLの順序")
    return {"body": body, "api_mutations": counts, "progress": markers}


def session(binary, work, db, version, section, record):
    with selectors.DefaultSelector() as selector, subprocess.Popen(
        [binary, "--config", "../config.json", "--api", "../api.json", "--mcp-server", "t13"], cwd=work / "process",
        env={"HOME": str(work)}, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE) as child:
        record.update(pid=child.pid, eof=False, forced=False)
        try:
            io = Session(child, selector, [])
            init = io.request(a.INIT, [], 20)
            same(init, {"capabilities": {"tools": {"listChanged": False}}, "protocolVersion": "2025-11-25",
                        "serverInfo": {"name": "t13", "version": version}}, "MCP初期化")
            io.send(b.request("notifications/initialized"), time.monotonic() + 20)
            listing = io.request(b.request("tools/list", 2), [], 20)
            same(listing, {"tools": [{"name": "entry", "title": "entry", "description": "", "inputSchema": SCHEMA}]},
                 "ツール一覧・入出力スキーマ")
            logs = io.logs()
            require(any(e["msg"] == "starting" and e.get("binary_version") == version and
                        e.get("go_version") == "go1.27.4" for e in logs), "製品版")
            record["initialized"] = True
            for request_id, case in enumerate(section, 3):
                step = dict(case=case.id, route=case.route, send_state="未送信", received=False)
                record["cases"].append(step)
                args = {"op": case.op, "route": case.route, "input": case.args}
                if case.error == "input":
                    del args["route"]
                io.mutation_row = step
                reply = io.request(b.request("tools/call", request_id, name="entry", arguments=args), [], 20)
                step["received"] = True
                step["observed"] = verdict(case, reply, io.logs(), work)
                io.mutation_row = None
                if db == "sqlite":
                    uri = (work / "fixture.db").as_uri() + "?mode=ro"
                    with contextlib.closing(sqlite3.connect(uri, uri=True)) as con:
                        actual = [dict(id=n, label=s) for n, s in con.execute("SELECT id,label FROM items ORDER BY id")]
                    same(actual, rows(case.state), "要求直後のSQLite確定行")
                    step["committed"] = actual
            io.finish()
            record["eof"] = True
        finally:
            try:
                if child.poll() is None:
                    child.kill()
                    record["forced"] = True
                record.update(exit=child.wait(timeout=8), reaped=True)
            except (OSError, subprocess.TimeoutExpired):
                record.update(reaped=False, cleanup_failure="製品回収未確認")


def run_group(binary, observer, db, version, sections, record):
    work = Path(tempfile.mkdtemp(prefix="t13-db-")).resolve()
    try:
        (work / "process").mkdir()
        assets(work, db)
        record["fixture_sha256"] = {p.name: a.digest(p) for p in sorted(work.iterdir()) if p.is_file()}
        record["initial"] = observe(observer, work, db, "seed", SEED)
        for index, section in enumerate(sections):
            # 初回は相対、再起動後は同じDBへの絶対パス。両版・両DBで同一条件。
            path = "fixture.db" if index == 0 else str(work / "fixture.db")
            config = {"DBType": db, "DBName": path, "MaxOpenConnections": 1, "MaxIdleConnections": 1,
                      "log": {"EnableLogging": False, "Level": "debug"}}
            if record["group"] == "limit-row":
                config["sqlResultLimits"] = {"maxRows": 1}
            if record["group"] == "limit-byte":
                config["sqlResultLimits"] = {"maxBytes": 10}
            (work / "config.json").write_text(encoded(config))
            item = {"cases": [], "config_sha256": a.digest(work / "config.json"),
                    "db_path_form": "relative" if index == 0 else "absolute"}
            record["sessions"].append(item)
            session(binary, work, db, version, section, item)
            require(item["eof"] and item["reaped"] and item["exit"] == 0 and not item["forced"], "製品停止未確認")
            item["committed"] = observe(observer, work, db, "read", section[-1].state)
    except (Exception, KeyboardInterrupt) as exc:
        record["first_failure"] = t12.t11.t05.failure(exc)
        if isinstance(exc, KeyboardInterrupt):
            raise
    finally:
        try:
            shutil.rmtree(work)
        except OSError:
            record["cleanup_failure"] = "一時資材削除失敗"
        record["removed"] = not work.exists()


def results(group, sections):
    require("first_failure" not in group, "最初の失敗")
    require(group["removed"] and not group.get("cleanup_failure"), "後始末未確認")
    facts = []
    planned = [[case.id for case in section] for section in sections]
    same([[s["case"] for s in item["cases"]] for item in group["sessions"]], planned, "実行順・要求数")
    for item in group["sessions"]:
        require(item["initialized"] and item["eof"] and item["exit"] == 0 and item["reaped"] and
                not item["forced"], "製品終了")
        require(all(s["received"] and s["send_state"] == "送信済み" for s in item["cases"]), "送受信未確認")
        facts.append([item["db_path_form"], item["cases"], item["committed"]])
    return [group["fixture_sha256"], group["initial"], facts]


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("baseline", type=Path)
    parser.add_argument("baseline_sha256")
    parser.add_argument("observer", type=Path)
    parser.add_argument("result", type=Path)
    opts = parser.parse_args()
    require((platform.system(), platform.machine()) == ("Darwin", "arm64"), "Mac ARM64環境")
    store = Path.home() / "NyanQL-stage04-efb9386"
    candidate = store / "extracted/release_package/NyanQL"
    require(a.digest(store / "NyanQL_macos-arm64.zip") == ZIP and a.digest(candidate) == CANDIDATE
            and a.digest(opts.baseline) == opts.baseline_sha256, "比較バイナリのSHA-256")
    verified = verify()
    report = dict(assets=verified, started=a.now(), baseline_commit=BASE, product_commit=PRODUCT, baseline_sha256=opts.baseline_sha256,
                  candidate_sha256=CANDIDATE, observer_sha256=a.digest(opts.observer), groups=[], differences=[])
    with os.fdopen(os.open(opts.result, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w", encoding="utf-8") as dest:
        try:
            for db in ("sqlite", "duckdb"):
                baseline = {}
                for label, binary, version in [("baseline", opts.baseline, "v1.0.25"),
                                               ("candidate", candidate, "sqlserver-test-efb9386")]:
                    for name, sections in groups(db):
                        current = {"db": db, "version": label, "group": name, "sessions": []}
                        report["groups"].append(current)
                        run_group(binary.resolve(), opts.observer.resolve(), db, version, sections, current)
                        try:
                            actual = results(current, sections)
                            if label == "baseline":
                                baseline[name] = actual
                            else:
                                same(actual, baseline.get(name), "版間の比較")
                        except a.Failure as exc:
                            report["differences"].append([db, label, name, current.get("first_failure", str(exc))])
        finally:
            report["ended"] = a.now()
            json.dump(report, dest, ensure_ascii=False, indent=2)
    for difference in report["differences"]:
        print(*difference)
    print("比較群", len(report["groups"]), "異常", len(report["differences"]))
    return int(bool(report["differences"]))


if __name__ == "__main__":
    sys.exit(main())
