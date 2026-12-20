"""T06。固定配布候補のMCP stdioと元表・退避表の独立観測。"""
import fcntl
import json
import os
import platform
import secrets
import selectors
import shutil
import signal
import ssl
import subprocess
import sys
import tempfile
import time
from pathlib import Path

import local

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
sys.path.insert(0, str(HERE.parent / "sqlserver-t05"))
import t05

a, b, t03, output = t05.a, t05.b, t05.t03, t05.output
require, same = a.require, t05.same
SIDES = ("items", "audit")
KEYS = ("K1", "K2", "K3", "K4")
COLUMNS = {"id", "code", "label", "old_label", "new_label", "marker"}
CA = t05.CA


def verify():
    hashes = t05.verify()
    manifest = HERE / "assets.sha256"
    files = [HERE / n for n in ("t06.py", "local.py", "test_t06.py", "observer/main.go",
                                "api.json", "cases.js", "expected.json")]
    files.extend((ROOT / "main_test.go", t05.HERE / "assets.sha256"))
    for folder in ("sql", "sqlite"):
        files.extend((HERE / folder).glob("*.sql"))
    entries = [line.split("  ", 1) for line in manifest.read_text().splitlines()]
    actual = {str(path.relative_to(ROOT)): a.digest(path) for path in files}
    require(len(actual) == len(entries) and actual == {n: h for h, n in entries}, "T06資材SHA-256")
    return {**hashes, "t06_manifest_sha256": a.digest(manifest)}


def fixtures(work, token, live):
    api = a.read_json((HERE / "api.json").read_bytes())
    shutil.copyfile(HERE / "cases.js", work / "cases.js")
    for path in sorted((HERE / "sql").glob("*.sql")):
        alternative = HERE / "sqlite" / path.name
        source = (alternative if not live and alternative.exists() else path).read_text()
        for side in SIDES:
            source = source.replace(f"[T06_{side.upper()}]", "[" + local.name(token, side, live) + "]")
        (work / path.name).write_text(source)
    cfg = {"MaxOpenConnections": 1, "MaxIdleConnections": 1, "log": {"EnableLogging": False, "Level": "debug"}}
    if live:
        for filename in ("connection-info.js", "connection-info.sql", "encryption.sql"):
            shutil.copyfile(a.T01 / filename, work / filename)
        api[t03.IDENTITY] = {"script": "connection-info.js"}
        api["t06"]["tools"].append(t03.IDENTITY)
        cfg.update(DBType="sqlserver", DBHost="127.0.0.1", DBPort="11433", DBName=b.DB, DBUser=t03.LOGIN,
                   DBPasswordEnv=b.PASSWORD, DBCAFile=str(CA), DBTrustServerCertificate=False)
    else:
        cfg.update(DBType="sqlite", DBName=str(work / "offline.sqlite"))
    (work / "config.json").write_text(json.dumps(cfg))
    (work / "api.json").write_text(json.dumps(api))
    return api["t06"]["tools"]


def valid_id(value):
    return type(value) is int and 0 < value <= 2147483647


def snapshot(rows, expected, known, new_keys):
    """不正な値・未知の列名は証跡に含めない。採番の根拠は観測側の元表。"""
    require(type(rows) is list and len(rows) <= 5, "観測行形式")
    evidence = {"observed": True, "rows_read": len(rows), "row_count_exact": len(rows) < 5, "keys": {}}
    seen = set()
    evidence.update(unexpected_rows=False, duplicate_key_or_id=False, invalid_id=False)
    match = len(rows) == len(expected)
    for row in rows:
        require(type(row) is list and len(row) == 3, "観測列数")
        ident, key, value = row
        if key not in expected:
            evidence["unexpected_rows"] = True
        if not valid_id(ident):
            evidence["invalid_id"] = True
        if key not in KEYS or not valid_id(ident):
            match = False
            continue
        unique = key not in evidence["keys"] and ident not in seen
        if not unique:
            evidence["duplicate_key_or_id"] = True
        value_match = key in expected and expected[key] == value
        id_match = known.get(key) == ident or (key in new_keys and key not in known and ident not in known.values())
        evidence["keys"][key] = {"id": ident, "unique": unique, "value_match": value_match, "id_match": id_match}
        match = match and unique and value_match and id_match
        seen.add(ident)
    evidence["missing_keys"] = sorted(set(expected) - set(evidence["keys"])) if evidence["row_count_exact"] else None
    evidence["matches"] = match and set(evidence["keys"]) == set(expected)
    return evidence


def observe_table(obs, side, expected, known, new_keys, target, stage):
    entry = target[side] = {"stage": stage, "observed": False}
    try:
        entry.update(snapshot(obs.rows(side), expected, known, new_keys))
    except (Exception, KeyboardInterrupt) as exc:
        entry["reason"] = t05.failure(exc)
        raise
    finally:
        entry["at"] = a.now()
    return entry


def capture(value, row):
    """型と列名を制限し、応答の検査で止まった場合にも安全な実測を残す。"""
    if isinstance(value, list):
        row["return_shape"] = "配列"
        row["returned_count"] = len(value)
        row["returned_key_ids"] = [[item["code"], item["id"]] for item in value
                                   if type(item) is dict and item.get("code") in KEYS and valid_id(item.get("id"))]
        cols = {k for item in value if type(item) is dict for k in item}
        row["known_columns"] = sorted(cols & COLUMNS)
        row["unknown_columns"] = bool(cols - COLUMNS)
    elif value is None:
        row["return_shape"] = "null"
    elif isinstance(value, dict):
        row["return_shape"] = "オブジェクト"
        t05.record_count(row, "MCP.structuredContent.value.rowsAffected", value.get("rowsAffected"))


def check_response(reply, route, case, row, markers):
    # 平文を許すのは固定応答全体の一致時だけ。整数1との等価比較を除外する。
    if reply.get("isError") is True and reply == t05.ERROR:
        a.inspect_private(json.dumps(reply), markers)
        require(case["error"], "想定外のMCP共通エラー")
        return {}
    field = "result" if route == "a" else "value"
    body = reply.get("structuredContent")
    if isinstance(body, dict) and field in body:
        value = body[field]
        if isinstance(value, list) or route == "b":
            capture(value, row)
    a.inspect_json(reply, markers)
    require(not case["error"], "違反想定の共通エラー")
    body = output.tool_body(reply)
    require(field in body, "応答の外形")
    value = body[field]
    want = {"success": True, "status": 200, "result": value} if route == "a" else {"value": value}
    same(body, want, "経路別の外形")
    if case["affected"] is not None:
        same(value, {} if route == "a" else {"rowsAffected": case["affected"]}, "更新結果")
        return {}
    expected = {item["code"]: item for item in case["rows"]}
    if not expected and route == "b":
        require(value is None, "直接呼出しの0行")
        return {}
    require(type(value) is list and len(value) == len(expected), "返却行数")
    ids = {}
    for item in value:
        require(type(item) is dict and set(item) == set(case["columns"]), "返却列")
        key, ident = item["code"], item["id"]
        require(type(key) is str and key in expected and key not in ids and valid_id(ident)
                and ident not in ids.values(), "返却キー・採番ID")
        same({k: v for k, v in item.items() if k != "id"}, expected[key], "返却値")
        ids[key] = ident
    return ids


def check_logs(session, markers, work, route, case, row):
    logs = session.logs(markers)
    if route == "a" and case["affected"] is not None:
        op = case["op"]
        matching = [e for e in logs if e.get("msg") == "sql_mutation_completed" and e.get("level") == "DEBUG"
                    and e.get("api") == op and e.get("file") == str(work / (op + ".sql"))]
        if len(matching) == 1:
            t05.record_count(row, "debug.rows_affected", matching[0].get("rows_affected"))
        require(len(logs) == len(matching) == 1 and row.get("affected") == case["affected"], "内部更新件数")
    else:
        require(not logs, "予期しない実行ログ")


def exchange(session, message, work, markers, route, case, row):
    session.mutation_row = row
    try:
        try:
            reply = session.request_limit(message, markers, 45)
            row["response_received"] = True
            returned = check_response(reply, route, case, row, markers)
            row.update(response_match=True, returned_ids=returned)
        except (Exception, KeyboardInterrupt):
            if row["send_state"] != "未送信":
                try:
                    check_logs(session, markers, work, route, case, row)
                except (Exception, KeyboardInterrupt):
                    pass
            raise
        check_logs(session, markers, work, route, case, row)
        return returned
    finally:
        session.mutation_row = None


def sequence(session, obs, work, markers, cases, report):
    allocated_ids = set()
    for route in ("a", "b"):
        known = {}
        before = {side: {} for side in SIDES}
        for case in cases:
            step = case["step"]
            phase = route + "/" + step
            print(phase, flush=True)
            report["phase"] = phase
            row = {"id": phase, "started": a.now(), "status": "FAIL", "send_state": "未送信",
                   "response_received": False, "pre": {}, "post": {}, "prior_ids": dict(known),
                   "expected_affected": case["affected"], "expected_columns": case["columns"],
                   "expected_rows": len(case["rows"]) if case["columns"] and not case["error"] else None}
            report["runs"].append(row)
            try:
                for side in SIDES:
                    entry = observe_table(obs, side, before[side], known, (), row["pre"], "送信前")
                    require(entry["matches"], "操作前の確定行")
                msg = b.request("tools/call", len(report["runs"]) + 3, name="mutation",
                                arguments={"route": route, "step": step})
                returned = exchange(session, msg, work, markers, route, case, row)
                new_keys = set(case["items"]) - set(before["items"])
                for side in SIDES:
                    entry = observe_table(obs, side, case[side], known, new_keys if side == "items" else (),
                                          row["post"], "要求応答後")
                    require(entry["matches"], "操作後の確定行 " + side)
                    if side == "items":
                        fresh = {entry["keys"][k]["id"] for k in new_keys}
                        row["new_ids_distinct"] = allocated_ids.isdisjoint(fresh)
                        require(row["new_ids_distinct"], "異なる登録行の採番ID重複")
                        allocated_ids.update(fresh)
                        known.update({k: v["id"] for k, v in entry["keys"].items()})
                require(all(known.get(k) == ident for k, ident in returned.items()), "返却IDと独立観測の不一致")
                row.update(status="共通エラー応答一致" if case["error"] else "PASS", observed_ids=dict(known))
                before = case
            except (Exception, KeyboardInterrupt) as exc:
                row["first_failure"] = t05.failure(exc)
                row["write_outcome"] = "未送信" if row["send_state"] == "未送信" else "不明・観測時点のみ"
                raise
            finally:
                row["ended"] = a.now()


def diagnose(obs, cases, report):
    row = report["runs"][-1] if report["runs"] else {}
    if "first_failure" not in row or row["send_state"] == "未送信":
        return
    case = next(c for c in cases if row["id"].endswith("/" + c["step"]))
    for side in SIDES:
        if side not in row["post"]:
            try:
                new_keys = set(case["items"]) - set(row["prior_ids"]) if side == "items" else ()
                observe_table(obs, side, case[side], row["prior_ids"], new_keys, row["post"], "製品回収後")
            except (Exception, KeyboardInterrupt):
                continue


def drive(session, obs, live, tools, cases, work, private, report):
    markers = [*private, b.DB, t03.LOGIN]
    init = session.request(a.INIT, markers, 45)
    require(init.get("protocolVersion") == output.PROTOCOL and init.get("serverInfo", {}).get("name") == "t06"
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
        require(pid != oid, "独立セッション")
        obs.request(f"authorize {pid}")
        report.update(product_session=pid)
        require(not session.logs(markers), "照合ログ")
    for route in SIDES:
        report["phase"] = "作表 " + route
        identity = obs.create(route)
        require(type(identity) is int and identity != 0, "所有ID")
        report["objects"][route] = identity
    sequence(session, obs, work, markers, cases, report)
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
    subprocess.run([go, "build", "-mod=readonly", "-o", str(exe), "./tools/sqlserver-t06/observer"],
                   env=env, cwd=ROOT, check=True, timeout=180)
    metadata = subprocess.check_output([go, "version", "-m", str(exe)], env=env, text=True)
    require(any(line.split()[:3] == ["dep", "github.com/microsoft/go-mssqldb", "v1.12.0"]
                for line in metadata.splitlines()), "観測器の固定ドライバ")
    return str(exe)


def run(mode):
    os.umask(0o077)
    live = mode == "live"
    dest = Path(tempfile.mkdtemp(prefix=f"t06-{mode}-", dir=b.ROOT if live else None)) / "result.json"
    print("結果保存先", dest, flush=True)
    token = secrets.token_hex(16)
    report = {"test": "T06", "mode": mode, "status": "FAIL", "phase": "事前確認", "started": a.now(),
              "macos": platform.mac_ver()[0], "arch": platform.machine(), "product": a.PRODUCT, "version": a.VERSION,
              "token": token, "objects": {}, "runs": [], "cleanup": "未開始", "privacy": "未確認"}
    secret = work = None
    try:
        require((platform.system(), platform.machine()) == ("Darwin", "arm64"), "対象OS・CPU")
        report.update(verify())
        cases = a.read_json((HERE / "expected.json").read_bytes())
        with tempfile.TemporaryDirectory(prefix="nyanql-t06-") as tmp:
            work = Path(tmp)
            tools = fixtures(work, token, live)
            env = {"HOME": tmp, "GIN_MODE": "release"}
            with (b.ROOT / ".t06.lock" if live else work / "lock").open("a") as lock:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                if live:
                    require(sys.stdin.isatty() and sys.stderr.isatty(), "対話端末")
                    exe = build_observer(work)
                    report.update(observer_sha256=a.digest(Path(exe)), go="go1.27.4", driver="v1.12.0")
                    ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT).load_verify_locations(cafile=str(CA))
                    secret = b.read_password()
                    env[b.PASSWORD] = secret
                    obs = t05.observe.Remote([exe, token, str(CA)], env)
                else:
                    obs = local.Local(work / "offline.sqlite", token)
                try:
                    report["cleanup"] = "未確認"
                    if live:
                        report["phase"] = "観測側の接続先照合"
                        other = obs.request("identity", timeout=30)
                        oid = other.get("session")
                        require(other.get("reference_match") is True and type(oid) is int and oid > 0, "観測側照合")
                        report.update(observer_session=oid, observer_reference_match=True)
                    command = [str(b.ROOT / a.BINARY), "--config", str(work / "config.json"), "--api",
                               str(work / "api.json"), "--mcp-server", "t06"]
                    report["phase"] = "起動"
                    with selectors.DefaultSelector() as io, subprocess.Popen(command, cwd=work, env=env, stdin=subprocess.PIPE,
                            stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True) as child:
                        report.update(pid=child.pid, forced=False)
                        try:
                            drive(t05.Session(child, io), obs, live, tools, cases, work,
                                  [b.PASSWORD] + ([secret] if live else []), report)
                        finally:
                            if child.poll() is None:
                                child.kill()
                                report["forced"] = True
                            report.update(exit_code=child.wait(), reaped=True)
                            diagnose(obs, cases, report)
                finally:
                    try:
                        obs.close()
                    except Exception:
                        # 元操作の停止理由を保持し、後始末失敗も独立して記録する。
                        report["cleanup"] = "未確認"
                    else:
                        report["cleanup"] = "確認済み"
                    finally:
                        if live:
                            report["observer_exit"] = obs.child.returncode
                            report["observer_reaped"] = obs.child.returncode is not None
            require(report["cleanup"] == "確認済み", "後始末未確認")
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
    if sys.argv[1:] not in (["offline"], ["live"]):
        sys.exit("offline または live を1つ指定してください。")
    sys.exit(run(sys.argv[1]))
