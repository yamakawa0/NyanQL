"""T07。固定MCP候補による共有トランザクションと別接続での確定行観測。"""
import fcntl
import json
import os
import platform
import re
import secrets
import selectors
import shutil
import signal
import sqlite3
import ssl
import subprocess
import sys
import tempfile
import time
from pathlib import Path

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
sys.path.insert(0, str(HERE.parent / "sqlserver-t06"))
import t06
import remote_t07

a, b, t03, output, t05 = t06.a, t06.b, t06.t03, t06.output, t06.t05
require, same, CA = a.require, t05.same, t05.CA
LIMIT = 17  # B、C各4正常要求×2行。17行目は上限超過の検出用。


def verify():
    report = t06.verify()
    original = a.T01 / "bundle.sha256"
    manifest = {n: h for h, n in (line.split("  ") for line in original.read_text().splitlines())}
    require(a.digest(a.T01 / "t01.py") == manifest["fixtures/t01.py"], "T01実行器")
    files = [HERE / n for n in ("t07.py", "test_t07.py", "test_causes.py", "cause_peer.js", "api.json", "cases.js", "expected.json",
                                "sql/first.sql", "sql/second.sql", "observer/main.go", "observer/diagnostics.go",
                                "observer/main_test.go", "remote_t07.py", "test_diagnostics.py")]
    files.extend([ROOT / "stage04_t07_test.go", t06.HERE / "assets.sha256"])
    manifest = HERE / "assets.sha256"
    entries = [line.split("  ", 1) for line in manifest.read_text().splitlines()]
    actual = {str(p.relative_to(ROOT)): a.digest(p) for p in files}
    require(len(entries) == len(actual) and actual == {n: h for h, n in entries}, "T07資材SHA-256")
    return {**report, "t07_manifest_sha256": a.digest(manifest)}


def table(token, live):
    require(re.fullmatch(r"[0-9a-f]{32}", token), "所有表名")
    return ("##" if live else "") + "nyanql_t07_" + token + "_items"


class Local(t06.local.Local):
    """SQLiteでは一時DB上の独立接続が表を所有する。所有照合・DROPはT06と共通。"""

    def __init__(self, path, token):
        self.conn = sqlite3.connect(path, timeout=3, isolation_level=None)
        self.names = {"items": table(token, False)}
        self.owned = {}

    def create(self, side):
        self.conn.execute("BEGIN IMMEDIATE")
        try:
            self.conn.execute(f"CREATE TABLE [{self.names[side]}] (id TEXT NOT NULL PRIMARY KEY, label TEXT NOT NULL)")
            ident = self.object_id(side)
            self.conn.commit()
        finally:
            self.conn.rollback()
        self.owned[side] = ident
        return ident

    def rows(self, side):
        deadline = time.monotonic() + 8
        self.conn.set_progress_handler(lambda: int(time.monotonic() >= deadline), 256)
        try:
            self.conn.execute("BEGIN")
            if side not in self.owned or self.object_id(side) != self.owned[side]:
                raise t05.observe.OwnershipError
            return [list(row) for row in self.conn.execute(
                f"SELECT id,label FROM [{self.names[side]}] ORDER BY id LIMIT {LIMIT}")]
        finally:
            self.conn.rollback()
            self.conn.set_progress_handler(None, 0)


def fixtures(work, token, live):
    api = a.read_json((HERE / "api.json").read_bytes())
    script = (HERE / "cases.js").read_text()
    if not live:
        declaration = "const t07SQLiteTable = null;"
        require(script.count(declaration) == 1, "予行用JSのDB種別")
        script = script.replace(declaration, f"const t07SQLiteTable = {json.dumps(table(token, False))};")
    (work / "cases.js").write_text(script)
    for name in api["pair"]["sql"]:
        sql = (HERE / "sql" / name).read_text()
        require(sql.count("[T07_TABLE]") == 1, "SQL原本")
        (work / name).write_text(sql.replace("[T07_TABLE]", "[" + table(token, live) + "]"))
    cfg = {"MaxOpenConnections": 1, "MaxIdleConnections": 1, "log": {"EnableLogging": False, "Level": "debug"}}
    if live:
        for filename in ("connection-info.js", "connection-info.sql", "encryption.sql"):
            shutil.copyfile(a.T01 / filename, work / filename)
        api[t03.IDENTITY] = {"script": "connection-info.js"}
        api["t07"]["tools"].append(t03.IDENTITY)
        cfg.update(DBType="sqlserver", DBHost="127.0.0.1", DBPort="11433", DBName=b.DB, DBUser=t03.LOGIN,
                   DBPasswordEnv=b.PASSWORD, DBCAFile=str(CA), DBTrustServerCertificate=False)
    else:
        cfg.update(DBType="sqlite", DBName=str(work / "offline.sqlite"))
    (work / "config.json").write_text(json.dumps(cfg))
    (work / "api.json").write_text(json.dumps(api))
    return api["t07"]["tools"]


def plan():
    cases = a.read_json((HERE / "expected.json").read_bytes())
    before = {}
    for route in ("b", "c"):
        for case in cases:
            after = before.copy()
            if case["failure"] is None:
                after[route + case["first"]] = case["before"]
                after[route + case["second"]] = case["after"]
            yield route, case, before, after
            before = after


def inspect_state(rows, before, after, target_keys=()):
    require(type(rows) is list and len(rows) <= LIMIT, "観測件数")
    require(all(type(r) is list and len(r) == 2 and all(type(v) is str for v in r) for r in rows), "観測行形式")
    found = dict(rows)
    exact = len(rows) < LIMIT
    keys = {}
    for key in sorted(set(before) | set(after) | set(target_keys)):
        keys[key] = {"present": key in found if key in found or exact else None,
                     "value_match": found[key] == after[key] if key in after and key in found else None}
    return {"observed": True, "row_count": len(rows), "exact": exact, "keys": keys,
            "unexpected_rows": any(key not in after for key, _ in rows), "duplicate_keys": len(rows) != len(found),
            "matches_before": exact and rows == [list(kv) for kv in sorted(before.items())],
            "matches_after": exact and rows == [list(kv) for kv in sorted(after.items())]}


def observe(obs, row, field, before, after):
    entry = row[field] = {"observed": False}
    try:
        entry.update(inspect_state(obs.rows("items"), before, after, row["target_keys"]))
    except (Exception, KeyboardInterrupt) as exc:
        entry["reason"] = t05.failure(exc)
        raise
    finally:
        entry["at"] = a.now()


def check_reply(reply, route, case, markers):
    if reply.get("isError") is True and reply == t05.ERROR:
        a.inspect_private(json.dumps(reply), markers)
        require(case["failure"] is not None, "想定外のMCP共通エラー")
        return
    a.inspect_json(reply, markers)
    require(case["failure"] is None, "共通エラー不一致")
    want = {"success": True, "status": 200, "result": {}} if route == "b" else {"first": 1, "second": 1}
    same(output.tool_body(reply), want, "正常応答")


def check_progress(events, work, route, case, row, dialect):
    # 端末・原本には固定分類だけを残す。順序と個数の一致も必須。
    stages = row["progress"] = []
    source = route + "-" + dialect + "-"
    causes = {"not_null": source + "not-null", "duplicate": source + "primary-key"}
    allowed = {"t07-" + label for label in causes.values()}
    allowed.update(("t07-" + route + "-unconfirmed", "t07-caught"))
    if route == "c":
        allowed.update(("t07-first-one", "t07-enter-second"))
    if case["failure"]:
        row["cause_match"] = False
    for e in events:
        require(e.get("level") == "DEBUG", "進捗ログ水準")
        if route == "b" and e.get("msg") == "sql_mutation_completed" and e.get("api") == "pair":
            require(type(e.get("rows_affected")) is int and e["rows_affected"] == 1, "内部件数")
            files = {str(work / "first.sql"): "first-one", str(work / "second.sql"): "second-one"}
            require(e.get("file") in files, "進捗SQL")
            stages.append(files[e["file"]])
        else:
            require(e.get("msg") == "script_console" and e.get("message") in allowed, "未知の進捗")
            stages.append(e["message"][4:])
    want = ["first-one"]
    if route == "c":
        want.append("enter-second")
    elif case["failure"] is None:
        want.append("second-one")
    if case["failure"]:
        expected = causes[case["failure"]]
        require(expected in stages, "期待する制約違反を確認できない")
        want.append(expected)
    if case["step"] == "caught":
        want.append("caught")
    same(stages, want, "SQL進捗の不一致")
    if case["failure"]:
        row["cause_match"] = True


def sequence(session, obs, work, markers, report, dialect):
    for index, (route, case, before, after) in enumerate(plan(), 4):
        phase = route + "/" + case["step"]
        report["phase"] = phase
        print(phase, flush=True)
        row = {"id": phase, "started": a.now(), "status": "FAIL", "send_state": "未送信",
               "response_received": False, "expected_rows": len(after),
               "target_keys": [route + case["first"], route + case["second"]]}
        report["runs"].append(row)
        try:
            observe(obs, row, "pre", before, before)
            require(row["pre"]["matches_before"], "操作前の確定行")
            msg = b.request("tools/call", index, name="transaction", arguments={"route": route, "step": case["step"]})
            session.mutation_row = row
            reply = session.request_limit(msg, markers, 45)
            row["response_received"] = True
            check_reply(reply, route, case, markers)
            row["response_match"] = True
            check_progress(session.logs(markers), work, route, case, row, dialect)
            observe(obs, row, "post", before, after)
            require(row["post"]["matches_after"], "操作後の確定行")
            row["status"] = "共通エラー応答一致" if case["failure"] else "PASS"
        except (Exception, KeyboardInterrupt) as exc:
            row["first_failure"] = t05.failure(exc)
            # 応答の形式・通信に異常があっても、取得できた安全な進捗だけを残す。
            if row["send_state"] != "未送信" and "progress" not in row and not row.get("response_match"):
                try:
                    check_progress(session.logs(markers), work, route, case, row, dialect)
                except (Exception, KeyboardInterrupt) as log_error:
                    row["progress_failure"] = t05.failure(log_error)
            raise
        finally:
            session.mutation_row = None
            row["ended"] = a.now()


def diagnose(obs, report):
    if not report["runs"]:
        return
    row = report["runs"][-1]
    if "first_failure" in row and row["send_state"] != "未送信" and not row.get("post", {}).get("observed"):
        _, _, before, after = list(plan())[len(report["runs"]) - 1]
        try:
            observe(obs, row, "after_product_stop", before, after)
        except (Exception, KeyboardInterrupt):
            pass  # 元の失敗は保持し、診断失敗は独立した観測欄に残す。


def drive(session, obs, live, tools, work, private, report):
    markers = [*private, b.DB, t03.LOGIN]
    init = session.request(a.INIT, markers, 45)
    require(init.get("protocolVersion") == output.PROTOCOL and init.get("serverInfo", {}).get("name") == "t07"
            and init["serverInfo"].get("version") == a.VERSION and isinstance(init.get("capabilities", {}).get("tools"), dict),
            "MCP初期化")
    session.send(b.request("notifications/initialized"))
    report["phase"] = "ツール一覧"
    listing = session.request(b.request("tools/list", 2), markers, 45)
    t05.check_tools(listing, tools)
    require(all("outputSchema" not in item for item in listing["tools"]), "JS出力スキーマ")
    startup = session.logs(markers)
    same([e.get("msg") for e in startup], ["starting", "config_loaded", "api_config_loaded", "mcp_stdio_starting"], "起動ログ")
    require(startup[0].get("go_version") == "go1.27.4" and startup[0].get("binary_version") == a.VERSION, "ビルド識別")
    report.update(initialized=True, tools_list=True)
    if live:
        report["phase"] = "両接続の照合"
        msg = b.request("tools/call", 3, name=t03.IDENTITY, arguments={})
        body = output.tool_body(session.request(msg, private, 45))
        output.identity(body, b.DB, t03.LOGIN, report)
        pid = body["rows"][0]["session_id"]
        oid = report["observer_session"]
        require(pid != oid, "SPID同一")
        obs.request(f"authorize {pid}")
        report.update(product_session=pid)
        require(not session.logs(markers), "照合ログ")
    report["phase"] = "作表"
    identity = obs.create("items")
    require(type(identity) is int and identity != 0, "所有ID")
    report["objects"]["items"] = identity
    sequence(session, obs, work, markers, report, "sqlserver" if live else "sqlite")
    report["phase"] = "EOF・停止"
    require(session.child.poll() is None, "EOF前終了")
    session.child.stdin.close()
    deadline = time.monotonic() + 8
    while session.io.get_map():
        session.pump(deadline)
    session.child.wait(timeout=max(0, deadline - time.monotonic()))
    require(not session.pending and session.child.returncode == 0, "EOF終了")
    same([e.get("msg") for e in session.logs(markers)], ["mcp_stdio_stopped"], "停止ログ")
    report.update(eof=True, privacy="PASS")


def build_observer(work):
    # 依存の追加やダウンロードをせず、今回照合したソースから一時バイナリを作る。
    env = {k: os.environ[k] for k in ("PATH", "HOME", "TMPDIR", "GOCACHE", "GOMODCACHE", "DEVELOPER_DIR") if k in os.environ}
    env.update(GOWORK="off", GOTOOLCHAIN="local", GOPROXY="off", GOFLAGS="", GOENV="off")
    go = shutil.which("go")
    require(go and subprocess.check_output([go, "version"], env=env).split()[2] == b"go1.27.4", "観測器のGo版")
    exe = work / "observer"
    subprocess.run([go, "build", "-mod=readonly", "-o", str(exe), "./tools/sqlserver-t07/observer"],
                   env=env, cwd=ROOT, check=True, timeout=180)
    metadata = subprocess.check_output([go, "version", "-m", str(exe)], env=env, text=True)
    require(any(line.split()[:3] == ["dep", "github.com/microsoft/go-mssqldb", "v1.12.0"]
                for line in metadata.splitlines()), "観測器の固定ドライバ")
    return str(exe)


def run_product(obs, live, tools, work, env, secret, report):
    command = [str(b.ROOT / a.BINARY), "--config", str(work / "config.json"), "--api",
               str(work / "api.json"), "--mcp-server", "t07"]
    report["phase"] = "起動"
    with selectors.DefaultSelector() as io, subprocess.Popen(command, cwd=work, env=env, stdin=subprocess.PIPE,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True) as child:
        report.update(pid=child.pid, forced=False)
        try:
            drive(t05.Session(child, io), obs, live, tools, work,
                  [b.PASSWORD] + ([secret] if live else []), report)
        finally:
            if child.poll() is None:
                child.kill()
                report["forced"] = True
            report.update(exit_code=child.wait(), reaped=True)
            diagnose(obs, report)


def run(mode):
    require(mode in ("live", "offline", "check"), "モード")
    os.umask(0o077)
    live = mode != "offline"
    dest = Path(tempfile.mkdtemp(prefix=f"t07-{mode}-", dir=b.ROOT if live else None)) / "result.json"
    print("結果保存先", dest, flush=True)
    token = secrets.token_hex(16)
    report = {"test": "T07", "mode": mode, "status": "FAIL", "phase": "事前確認", "started": a.now(),
              "macos": platform.mac_ver()[0], "arch": platform.machine(), "product": a.PRODUCT, "version": a.VERSION,
              "token": token, "objects": {}, "runs": [], "cleanup": "未開始", "privacy": "未確認"}
    secret = work = None
    try:
        require((platform.system(), platform.machine()) == ("Darwin", "arm64"), "対象OS・CPU")
        report.update(verify())
        with tempfile.TemporaryDirectory(prefix="nyanql-t07-") as tmp:
            work = Path(tmp)
            tools = [] if mode == "check" else fixtures(work, token, live)
            env = {"HOME": tmp, "GIN_MODE": "release"}
            with (b.ROOT / ".t07.lock" if live else work / "lock").open("a") as lock:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                if live:
                    require(sys.stdin.isatty() and sys.stderr.isatty(), "対話端末")
                    report["phase"] = "観測器のビルド"
                    exe = build_observer(work)
                    report.update(observer_sha256=a.digest(Path(exe)), go="go1.27.4", driver="v1.12.0")
                    report["phase"] = "専用CA読込み"
                    try:
                        ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT).load_verify_locations(cafile=str(CA))
                    except (OSError, ValueError):
                        raise a.Failure("専用CA読込み失敗") from None
                    report["phase"] = "非表示入力"
                    secret = b.read_password()
                    env[b.PASSWORD] = secret
                    report["phase"] = "観測器起動"
                    obs = remote_t07.Remote([exe, token, str(CA), mode], env, report, read_only=mode == "check")
                else:
                    obs = Local(work / "offline.sqlite", token)
                try:
                    report["cleanup"] = "未確認"
                    if live:
                        report["phase"] = "観測側の接続先照合"
                        other = obs.request("identity", timeout=30)
                        oid = other.get("session")
                        require(other.get("reference_match") is True, "観測側照合不一致")
                        require(type(oid) is int and 0 < oid <= 32767, "SPID不正")
                        report.update(observer_session=oid, observer_reference_match=True)
                    if mode != "check":
                        run_product(obs, live, tools, work, env, secret, report)
                finally:
                    try:
                        obs.close()
                    except (Exception, KeyboardInterrupt) as exc:
                        if live:
                            report["observer_cleanup_failure"] = t05.failure(exc) if isinstance(exc, (a.Failure, KeyboardInterrupt, subprocess.TimeoutExpired)) else "観測器の終了・後始末失敗"
                        # 元操作の停止理由を保持し、後始末失敗も独立して記録する。
                        report["cleanup"] = "未確認"
                    else:
                        report["cleanup"] = "確認済み"
                    finally:
                        if live:
                            report["observer_exit"] = obs.child.returncode
                            report["observer_reaped"] = obs.child.returncode is not None
            require(report["cleanup"] == "確認済み", "後始末未確認")
            if live:
                require("observer_first_failure" not in report, "観測器の失敗通知")
                require(remote_t07.completed_trace(report, mode), "観測器の診断記録不完全")
            if mode == "check":
                report["privacy"] = "PASS"
        report.update(status="completed", phase="完了")
    except (Exception, KeyboardInterrupt) as exc:
        last = report["runs"][-1] if report["runs"] else {}
        report["reason"] = last.get("first_failure", t05.failure(exc))
    report.update(ended=a.now(), fixtures_removed=work is None or not work.exists())
    ok = b.save(dest, report, [secret] if secret else [])
    return 0 if ok and report["status"] == "completed" and report["fixtures_removed"] else 1


if __name__ == "__main__":
    def interrupt(signum, frame):
        raise KeyboardInterrupt
    for sig in (signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, interrupt)
    if sys.argv[1:] not in (["offline"], ["live"], ["check"]):
        sys.exit("offline、live、check のいずれかを1つ指定してください。")
    sys.exit(run(sys.argv[1]))
