"""T05 配布候補。実DBモードの実行は準備レビュー・利用者承認後に限る。"""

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

import observe

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
sys.path.insert(0, str(HERE.parent / "sqlserver-t04"))
import t04

a, b, output, t03 = t04.a, t04.b, t04.output, t04.t03
require = a.require
ERROR = {"isError": True, "content": [{"type": "text", "text": "Tool execution failed"}]}
CA = Path.home() / ".config/nyanql-probe/ca.pem"


def verify():
    manifests = t04.verify(b.ROOT)
    manifests["t04_manifest_sha256"] = manifests.pop("assets_manifest_sha256")
    manifest = HERE / "assets.sha256"
    files = [HERE / name for name in ("api.json", "cases.js", "expected.json", "t05.py", "observe.py",
                                       "test_t05.py", "test_review.py", "observer/main.go", "observer/main_test.go", "sql/insert.sql", "sql/update.sql", "sql/delete.sql")]
    files += [ROOT / "stage04_t05_test.go", t04.HERE / "assets.sha256", ROOT / "go.mod", ROOT / "go.sum"]
    entries = [line.split("  ", 1) for line in manifest.read_text().splitlines()]
    actual = {str(p.relative_to(ROOT)): a.digest(p) for p in files}
    require(len(entries) == len(actual) and actual == {n: h for h, n in entries}, "T05資材SHA-256")
    return {**manifests, "t05_manifest_sha256": a.digest(manifest)}


def fixtures(work, token, live):
    api = a.read_json((HERE / "api.json").read_bytes())
    shutil.copyfile(HERE / "cases.js", work / "cases.js")
    for route in ("a", "b"):
        name = observe.table(token, route, live)
        for op in ("insert", "update", "delete"):
            source = (HERE / "sql" / (op + ".sql")).read_text()
            require(source.count("[T05_TABLE]") == 1, "表の置換")
            (work / f"{route}_{op}.sql").write_text(source.replace("[T05_TABLE]", f"[{name}]"))
    cfg = {"MaxOpenConnections": 1, "MaxIdleConnections": 1, "log": {"EnableLogging": False, "Level": "debug"}}
    if live:
        for name in ("connection-info.js", "connection-info.sql", "encryption.sql"):
            shutil.copyfile(a.T01 / name, work / name)
        api[t03.IDENTITY] = {"script": "connection-info.js"}
        api["t05"]["tools"].append(t03.IDENTITY)
        cfg.update(DBType="sqlserver", DBHost="127.0.0.1", DBPort="11433", DBName=b.DB, DBUser=t03.LOGIN,
                   DBPasswordEnv=b.PASSWORD, DBCAFile=str(CA), DBTrustServerCertificate=False)
    else:
        cfg.update(DBType="sqlite", DBName=str(work / "offline.sqlite"))
    (work / "config.json").write_text(json.dumps(cfg))
    (work / "api.json").write_text(json.dumps(api))
    return api["t05"]["tools"]


def same(actual, expected, label):
    require(json.dumps(actual, sort_keys=True) == json.dumps(expected, sort_keys=True), label)


def response(result, route, n):
    if n is None:
        same(result, ERROR, "制約違反想定の共通応答")
        return
    want = {"success": True, "status": 200, "result": {}} if route == "a" else {"rowsAffected": n}
    same(output.tool_body(result), want, "更新応答")


def record_count(row, source, value):
    # ドライバの更新件数として表現可能な値だけを保存する。真偽値・小数・文字列は含めない。
    if type(value) is int and 0 <= value < 2**63:
        row.update(affected=value, affected_source=source)


def step_logs(lines, work, route, case, row=None):
    n = case["affected"]
    api = "a_" + case["op"]
    matches = [e for e in lines if e.get("msg") == "sql_mutation_completed" and e.get("level") == "DEBUG"
               and e.get("api") == api and e.get("file") == str(work / (api + ".sql"))]
    if row is not None and route == "a" and len(matches) == 1:
        record_count(row, "debug.rows_affected", matches[0].get("rows_affected"))
    if n is None:
        # stdioは共通エラーを返す。Exec失敗時に完了件数は記録されない。
        require(not lines, "失敗要求の予期しないログ")
    elif route == "a":
        require(len(lines) == 1, "内部更新回数")
        require(len(matches) == 1, "内部更新の対応")
        same(matches[0].get("rows_affected"), n, "内部更新件数")
        return matches[0]["rows_affected"]
    else:
        require(not lines, "予期しない実行ログ")


class Session(t04.Stdio):
    mutation_row = None

    def send(self, message):
        if self.mutation_row is None:
            return super().send(message)
        frame = json.dumps(message).encode() + b"\n"
        require(self.child.poll() is None, "製品が送信前に終了")
        # writeまたはflushの途中で失敗すると、相手に渡ったバイト数は確定できない。
        self.mutation_row["send_state"] = "不明"
        require(self.child.stdin.write(frame) == len(frame), "要求送信不明")
        self.child.stdin.flush()
        self.mutation_row["send_state"] = "送信済み"

    def logs(self, markers):
        # 製品は当該ログを書き終えてから応答する。次要求の前にパイプ内の残りも回収する。
        deadline = time.monotonic() + 2
        while self.io.select(0):
            self.pump(deadline)
        raw = bytes(self.errors)
        self.errors.clear()
        a.inspect_private(raw, markers)
        events = []
        for line in raw.splitlines():
            event = a.read_json(line)
            a.inspect_json(event, markers)
            require(isinstance(event, dict), "ログ形式")
            events.append(event)
        return events


def check_tools(reply, expected):
    tools = reply.get("tools")
    require(isinstance(tools, list) and len(tools) == len(expected), "ツール一覧")
    names = set()
    for tool in tools:
        require(isinstance(tool, dict) and isinstance(tool.get("name"), str), "ツール一覧")
        schema = tool.get("inputSchema")
        require(isinstance(schema, dict) and schema.get("type") == "object", "ツール入力スキーマ")
        names.add(tool["name"])
    require(len(names) == len(tools) and names == set(expected), "ツール一覧")


def failure(exc):
    # 例外本文を保存するのは既存検査器が固定分類を返した場合だけ。
    if isinstance(exc, a.Failure):
        return str(exc)
    if isinstance(exc, KeyboardInterrupt):
        return "中断"
    if isinstance(exc, (TimeoutError, subprocess.TimeoutExpired)):
        return "時間上限"
    if isinstance(exc, observe.OwnershipError):
        return "所有ID未確認"
    if isinstance(exc, observe.LostSync):
        return "観測器同期不明"
    if isinstance(exc, observe.Rejected):
        return "観測器が拒否・所有未確認"
    return "環境・通信・観測・後始末"


def snapshot(rows, before, after):
    # TOP/LIMIT 4。4件目まで読んだ場合、見えないキーを「不存在」にしない。
    require(isinstance(rows, list) and len(rows) <= 4 and all(
        isinstance(pair, list) and len(pair) == 2 and type(pair[0]) is int and type(pair[1]) is str
        for pair in rows), "観測行形式")
    exact = len(rows) < 4
    old, want, found = dict(before), dict(after), dict(rows)
    require(len(found) == len(rows), "観測キー重複")
    keys = {}
    for key in (10, 20, 30, 90):
        present = key in found
        keys[str(key)] = {
            "present": True if present else (False if exact else None),
            "value_matches_before": found[key] == old[key] if present and key in old else None,
            "value_matches_after": found[key] == want[key] if present and key in want else None,
        }
    return {"observed": True, "rows_read": len(rows), "row_count_exact": exact,
            "matches_before": rows == before, "matches_after": rows == after,
            "unexpected_rows": any(key not in want for key in found), "keys": keys}


def observe_after(obs, route, before, after, row, side, stage):
    entry = {"observed": False, "stage": stage}
    row["post"][side] = entry
    try:
        entry.update(snapshot(obs.rows(route), before, after))
    except (Exception, KeyboardInterrupt) as exc:
        entry["reason"] = failure(exc)
        raise
    finally:
        entry["at"] = a.now()
    return entry


def mutation(session, message, markers, work, route, case, row):
    session.mutation_row = row
    try:
        try:
            # IDを照合したフレームから件数を採取する。応答形式・秘密情報は続けて検証する。
            result = session.request_limit(message, markers, 45)
            row["response_received"] = True
            body = result.get("structuredContent")
            if route == "b" and isinstance(body, dict):
                record_count(row, "MCP.structuredContent.rowsAffected", body.get("rowsAffected"))
            if result != ERROR or case["affected"] is not None:
                a.inspect_json(result, markers)
            response(result, route, case["affected"])
        except (Exception, KeyboardInterrupt):
            if route == "a" and row["send_state"] != "未送信":
                # 応答側が先に失敗しても、その要求のログに有効な計測値があれば別に採取する。
                try:
                    step_logs(session.logs(markers), work, route, case, row)
                except (Exception, KeyboardInterrupt):
                    pass
            raise
        step_logs(session.logs(markers), work, route, case, row)
    finally:
        session.mutation_row = None


def diagnose(obs, cases, report):
    if not report["runs"]:
        return
    row = report["runs"][-1]
    if "first_failure" not in row or row["send_state"] == "未送信":
        return
    # kill/wait後、DROP前の独立した読取り。既に観測または所有照合に失敗した表は再度読まない。
    route, step = row["id"].split("/")
    index = next(i for i, case in enumerate(cases) if case["step"] == step)
    before = cases[index - 1]["after"] if index else []
    other = "b" if route == "a" else "a"
    for side, name, old, want in (("target", route, before, cases[index]["after"]), ("other", other, [], [])):
        if side in row["post"]:
            continue
        try:
            observe_after(obs, name, old, want, row, side, "製品回収後")
        except (Exception, KeyboardInterrupt):
            # 追加観測の固定分類は各表に残る。最初の例外を維持して後始末に進む。
            continue


def drive(session, obs, live, tools, cases, work, private, report):
    markers = [*private, b.DB, t03.LOGIN]
    init = session.request(a.INIT, markers, 45)
    require(init.get("protocolVersion") == output.PROTOCOL and init.get("serverInfo", {}).get("name") == "t05"
            and init["serverInfo"].get("version") == a.VERSION and isinstance(init.get("capabilities", {}).get("tools"), dict),
            "MCP初期化")
    session.send(b.request("notifications/initialized"))
    report["phase"] = "ツール一覧"
    check_tools(session.request(b.request("tools/list", 2), markers, 45), tools)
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
    for route in ("a", "b"):
        report["phase"] = "作表 " + route
        identity = obs.create(route)
        require(type(identity) is int and identity != 0, "所有ID")
        report["objects"][route] = identity
    number = 4
    for route, other in (("a", "b"), ("b", "a")):
        before = []
        for case in cases:
            phase = route + "/" + case["step"]
            print(phase, flush=True)
            report["phase"] = phase
            row = {"id": phase, "route": route, "started": a.now(), "status": "FAIL", "expected": case["affected"],
                   "send_state": "未送信", "response_received": False, "post": {}}
            report["runs"].append(row)
            try:
                pre = snapshot(obs.rows(route), before, before)
                row["before_match"] = pre["matches_before"]
                if not row["before_match"]:
                    row["pre"] = pre
                    raise a.Failure("操作前の確定行")
                message = b.request("tools/call", number, name="mutation", arguments={"route": route, "step": case["step"]})
                number += 1
                n = case["affected"]
                mutation(session, message, markers, work, route, case, row)
                target = observe_after(obs, route, before, case["after"], row, "target", "要求応答後")
                require(target["matches_after"], "操作後の確定行")
                foreign = observe_after(obs, other, [], [], row, "other", "要求応答後")
                require(foreign["matches_after"], "他経路の確定行")
                before = case["after"]
                row.update(status="共通エラー応答一致" if n is None else "PASS", committed_rows=target["rows_read"],
                           after_match=True, other_empty=True)
            except (Exception, KeyboardInterrupt) as exc:
                row["first_failure"] = failure(exc)
                row["write_outcome"] = "未送信" if row["send_state"] == "未送信" else "不明・観測時点のみ"
                raise
            finally:
                row["ended"] = a.now()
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
    subprocess.run([go, "build", "-mod=readonly", "-o", str(exe), "./tools/sqlserver-t05/observer"],
                   env=env, cwd=ROOT, check=True, timeout=180)
    metadata = subprocess.check_output([go, "version", "-m", str(exe)], env=env, text=True)
    require(any(line.split()[:3] == ["dep", "github.com/microsoft/go-mssqldb", "v1.12.0"]
                for line in metadata.splitlines()), "観測器の固定ドライバ")
    return str(exe)


def run(mode):
    os.umask(0o077)
    live = mode == "live"
    dest = Path(tempfile.mkdtemp(prefix=f"t05-{mode}-", dir=b.ROOT if live else None)) / "result.json"
    print("結果保存先", dest, flush=True)
    token = secrets.token_hex(16)
    report = {"test": "T05", "mode": mode, "status": "FAIL", "phase": "事前確認", "started": a.now(),
              "macos": platform.mac_ver()[0], "arch": platform.machine(), "product": a.PRODUCT, "version": a.VERSION,
              "token": token, "objects": {}, "runs": [], "cleanup": "未開始"}
    secret = work = None
    try:
        require((platform.system(), platform.machine()) == ("Darwin", "arm64"), "対象OS・CPU")
        report.update(verify())
        cases = a.read_json((HERE / "expected.json").read_bytes())
        with tempfile.TemporaryDirectory(prefix="nyanql-t05-") as tmp:
            work = Path(tmp)
            tools = fixtures(work, token, live)
            env = {"HOME": tmp, "GIN_MODE": "release"}
            with (b.ROOT / ".t05.lock" if live else work / "lock").open("a") as lock:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                if live:
                    require(sys.stdin.isatty() and sys.stderr.isatty(), "対話端末")
                    exe = build_observer(work)
                    report.update(observer_sha256=a.digest(Path(exe)), go="go1.27.4", driver="v1.12.0")
                    ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT).load_verify_locations(cafile=str(CA))
                    secret = b.read_password()
                    env[b.PASSWORD] = secret
                    obs = observe.Remote([exe, token, str(CA)], env)
                else:
                    obs = observe.Local(work / "offline.sqlite", token)
                try:
                    report["cleanup"] = "未確認"
                    if live:
                        report["phase"] = "観測側の接続先照合"
                        other = obs.request("identity", timeout=30)
                        oid = other.get("session")
                        require(other.get("reference_match") is True and type(oid) is int and oid > 0, "観測側照合")
                        report.update(observer_session=oid, observer_reference_match=True)
                    command = [str(b.ROOT / a.BINARY), "--config", str(work / "config.json"), "--api",
                               str(work / "api.json"), "--mcp-server", "t05"]
                    report["phase"] = "起動"
                    with selectors.DefaultSelector() as io, subprocess.Popen(command, cwd=work, env=env, stdin=subprocess.PIPE,
                            stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True) as child:
                        report.update(pid=child.pid, forced=False)
                        try:
                            drive(Session(child, io), obs, live, tools, cases, work,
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
        report["reason"] = last.get("first_failure", failure(exc))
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
