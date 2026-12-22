"""T12-A。固定Mac候補のMCP stdioと、専用の一時SQLiteだけを使用する。"""
import contextlib
import hashlib
import json
import os
import platform
import selectors
import shutil
import signal
import sqlite3
import subprocess
import sys
import tempfile
import time
from pathlib import Path

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
sys.path.insert(0, str(HERE.parent / "sqlserver-t11"))
import t11

a, b, require = t11.a, t11.b, t11.require
T11_COMMIT = "3259c44ca55f2365d338b379e7a516d6acb7a6d9"
T11_MANIFEST = "278878cded280c6b72a516b6b9cd212496986646560cda12fe6c8f59c55f764a"
SEED = [(1, "日本語"), (2, "O'Brien")]
MARKERS = [b.PASSWORD, b.DB, t11.t05.t03.LOGIN]
CAUSE = ["t12-first-one", "t12-child-duplicate", "t12-parent-caught"]


def verify():
    hashes = t11.t05.verify()
    for stage, (commit, expected) in {**t11.PRIOR, "t11": (T11_COMMIT, T11_MANIFEST)}.items():
        manifest = HERE.parent / ("sqlserver-" + stage) / "assets.sha256"
        require(a.digest(manifest) == expected, "受理済み資材一覧")
        for line in manifest.read_text().splitlines():
            digest, name = line.split("  ", 1)
            if name == "main_test.go":
                data = subprocess.check_output(["git", "show", commit + ":" + name], cwd=ROOT)
                actual = hashlib.sha256(data).hexdigest()
            else:
                actual = a.digest(ROOT / name)
            require(actual == digest, "受理済み資材")
        hashes[stage + "_manifest_sha256"] = expected
    manifest = HERE / "assets.sha256"
    files = [ROOT / "main_test.go", *[p for p in HERE.iterdir() if p.is_file() and p != manifest]]
    require(sorted(a.digest(p) + "  " + str(p.relative_to(ROOT)) for p in files)
            == sorted(manifest.read_text().splitlines()), "T12資材一覧")
    return dict(**hashes, t12_manifest=a.digest(manifest))


def listing(result):
    names = ["via_api", "via_sql", "rollback"]
    t11.t05.check_tools(result, names)
    tools = {entry["name"]: entry for entry in result["tools"]}
    row = {"type": "object", "additionalProperties": False, "required": ["id", "label"],
           "properties": {"id": {"type": "integer"}, "label": {"type": "string"}}}
    declared = {"type": "object", "additionalProperties": False, "required": ["rows"],
                "properties": {"rows": {"type": "array", "items": row}}}
    require(tools["via_api"].get("outputSchema") == declared and
            all("outputSchema" not in tools[name] for name in ("via_sql", "rollback")), "公開出力スキーマ")
    # 固定候補・試験JSの3契約だけを扱う。未知の制約や参照は解釈せず停止する。
    inputs = {name: tools[name]["inputSchema"] for name in names}
    expected = json.loads((HERE / "input_schemas.json").read_text(encoding="utf-8"))
    t11.t05.same(inputs, expected, "公開入力スキーマ不一致")
    return inputs


def check_plan(inputs, plan):
    # listingで全キーワードとJSON型が一致した公開スキーマに対して検査する。
    require(len(plan) == 8, "予定要求数")
    for name, args, _ in plan:
        require(name in inputs and isinstance(args, dict), "予定要求のツール・引数形式")
        schema = inputs[name]
        fields = schema["properties"]
        require(set(schema.get("required", [])) <= args.keys(), "予定要求の必須引数")
        require(schema["additionalProperties"] or args.keys() <= fields.keys(), "予定要求の追加引数")
        if "nyan_mode" in args:
            require(args["nyan_mode"] in fields["nyan_mode"]["enum"], "予定要求の実行モード")
        if "ids" in fields and "ids" in args:
            # JSON Schemaのintegerは小数部が0のJSON数も許容する。真偽値は含まない。
            require(isinstance(args["ids"], list) and
                    all(type(n) is int or (type(n) is float and n.is_integer()) for n in args["ids"]),
                    "予定要求の整数配列")


def requests():
    for tool in ("via_api", "via_sql"):
        for ids, rows in [([], [] if tool == "via_api" else None), ([2], SEED[1:]), ([2, 1], SEED)]:
            yield tool, {"ids": ids}, rows
    yield "rollback", {}, None
    yield "via_api", {"ids": [1, 2]}, SEED


def response(reply, log, tool, rows):
    messages = [e.get("message") for e in log if e.get("msg") == "script_console"]
    if reply.get("isError") is True and reply == t11.t05.ERROR:
        a.inspect_private(json.dumps(reply), MARKERS)
        require(tool == "rollback" and messages == CAUSE, "想定失敗の進捗・原因")
        return "期待失敗"
    a.inspect_json(reply, MARKERS)
    require(tool != "rollback" and not messages, "想定外の成功・進捗")
    want = None if rows is None else [{"id": n, "label": label} for n, label in rows]
    t11.t05.same(t11.t05.output.tool_body(reply), {"rows": want}, "MCP両表現と合成固定行")
    return "PASS"


def observe(conn):
    # 上限超過時にもDB全体や任意値を診断に保存しない。
    require(conn.execute("SELECT id,label FROM t12_rows ORDER BY id LIMIT 3").fetchall() == SEED, "確定行不一致")


def drive(child, io, observer, report):
    session = t11.Session(child, io, MARKERS)
    init = session.request(a.INIT, MARKERS, 30)
    require(init.get("protocolVersion") == t11.t05.output.PROTOCOL and
            init.get("serverInfo") == {"name": "t12", "version": a.VERSION} and
            isinstance(init.get("capabilities", {}).get("tools"), dict), "初期化")
    session.send(b.request("notifications/initialized"), time.monotonic() + 30)
    inputs = listing(session.request(b.request("tools/list", 2), MARKERS, 30))
    plan = tuple(requests())
    check_plan(inputs, plan)
    logs = session.logs()
    require(logs and logs[0].get("binary_version") == a.VERSION and logs[0].get("go_version") == "go1.27.4",
            "候補ビルド識別")
    report["schemas_match"] = True
    report["validated_requests"] = len(plan)
    observe(observer)
    report["observations"] = 1
    for number, (tool, args, rows) in enumerate(plan, 3):
        record = dict(id=number, tool=tool, send_state="未送信", received=False, status="未確認")
        report["runs"].append(record)
        session.mutation_row = record
        reply = session.request(b.request("tools/call", number, name=tool, arguments=args), MARKERS, 30)
        record["received"] = True
        record["status"] = response(reply, session.logs(), tool, rows)
        session.mutation_row = None
        observe(observer)
        report["observations"] += 1
    session.finish()
    report["eof"] = True


def run():
    require(sys.argv[1:] == ["offline"] and (platform.system(), platform.machine()) == ("Darwin", "arm64"),
            "予行モード・環境")
    report = dict(mode="offline", started=a.now(), version=a.VERSION, runs=[], forced=False,
                  privacy="未確認", cleanup="未確認", status="FAIL", **verify())
    dest = Path(tempfile.mkdtemp(prefix="t12-offline-")) / "result.json"
    work = Path(tempfile.mkdtemp(prefix="nyanql-t12-"))
    try:
        for asset in HERE.iterdir():
            if asset.suffix in {".js", ".sql"} or asset.name == "api.json":
                shutil.copyfile(asset, work / asset.name)
        cfg = {"DBType": "sqlite", "DBName": str(work / "fixture.db"), "MaxOpenConnections": 1,
               "MaxIdleConnections": 1, "log": {"EnableLogging": False, "Level": "debug"}}
        (work / "config.json").write_text(json.dumps(cfg))
        with contextlib.closing(sqlite3.connect(cfg["DBName"])) as seed:
            seed.execute("CREATE TABLE t12_rows(id INTEGER PRIMARY KEY, label TEXT NOT NULL)")
            seed.executemany("INSERT INTO t12_rows VALUES (?,?)", SEED)
            seed.commit()
        command = [str(b.ROOT / a.BINARY), "--config", "config.json", "--api", "api.json", "--mcp-server", "t12"]
        with contextlib.closing(sqlite3.connect((work / "fixture.db").as_uri() + "?mode=ro", uri=True)) as observer, \
                selectors.DefaultSelector() as io, subprocess.Popen(command, cwd=work,
                env={"HOME": str(work), "GIN_MODE": "release"}, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                stderr=subprocess.PIPE, start_new_session=True) as child:
            report["pid"] = child.pid
            try:
                drive(child, io, observer, report)
            finally:
                if child.poll() is None:
                    child.kill()
                    report["forced"] = True
                report.update(exit_code=child.wait(), reaped=True)
        report.update(status="completed", privacy="PASS")
    except (Exception, KeyboardInterrupt) as exc:
        report["reason"] = t11.t05.failure(exc)
        if report["reason"] == "privacy":
            report["privacy"] = "FAIL"
    finally:
        try:
            shutil.rmtree(work)
        except (OSError, KeyboardInterrupt):
            report.setdefault("reason", "一時資材削除未確認")
            report["status"] = "FAIL"
    report.update(ended=a.now(), fixtures_removed=not work.exists())
    if report["fixtures_removed"] and ("pid" not in report or report.get("reaped")):
        report["cleanup"] = "確認済み"
    saved = b.save(dest, report, MARKERS)
    print("予行結果", dest)
    return 0 if saved and report["status"] == "completed" and report["cleanup"] == "確認済み" else 1


if __name__ == "__main__":
    def interrupt(*_):
        raise KeyboardInterrupt
    for sig in (signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, interrupt)
    os.umask(0o077)
    try:
        sys.exit(run())
    except (Exception, KeyboardInterrupt) as exc:
        sys.exit("予行停止 " + t11.t05.failure(exc))
