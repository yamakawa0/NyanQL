"""T05 配布候補。実DBモードの実行は準備レビュー・利用者承認後に限る。"""

import fcntl
import json
import os
from pathlib import Path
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
                                       "test_t05.py", "observer/main.go", "observer/main_test.go", "sql/insert.sql", "sql/update.sql", "sql/delete.sql")]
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


def step_logs(lines, work, route, case):
    n = case["affected"]
    if n is None:
        # stdioは共通エラーを返す。Exec失敗時に完了件数は記録されない。
        require(not lines, "失敗要求の予期しないログ")
    elif route == "a":
        api = "a_" + case["op"]
        require(len(lines) == 1, "内部更新回数")
        e = lines[0]
        require(e.get("msg") == "sql_mutation_completed" and e.get("level") == "DEBUG" and e.get("api") == api
                and e.get("file") == str(work / (api + ".sql")), "内部更新の対応")
        same(e.get("rows_affected"), n, "内部更新件数")
        return e["rows_affected"]
    else:
        require(not lines, "予期しない実行ログ")


class Session(t04.Stdio):
    def logs(self, markers):
        # 製品は当該ログを書き終えてから応答する。次要求の前にパイプ内の残りも回収する。
        while self.io.select(0):
            self.pump(time.monotonic() + 2)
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


def drive(session, obs, live, tools, cases, work, private, report):
    markers = [*private, b.DB, t03.LOGIN]
    init = session.request(a.INIT, markers, 45)
    require(init.get("protocolVersion") == output.PROTOCOL and init.get("serverInfo", {}).get("name") == "t05"
            and init["serverInfo"].get("version") == a.VERSION and isinstance(init.get("capabilities", {}).get("tools"), dict),
            "MCP初期化")
    session.send(b.request("notifications/initialized"))
    listed = session.request(b.request("tools/list", 2), markers, 45)["tools"]
    same(sorted(t["name"] for t in listed), sorted(tools), "ツール一覧")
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
            row = {"id": phase, "started": a.now(), "status": "FAIL", "expected": case["affected"]}
            report["runs"].append(row)
            try:
                same(obs.rows(route), before, "操作前の確定行")
                message = b.request("tools/call", number, name="mutation", arguments={"route": route, "step": case["step"]})
                number += 1
                n = case["affected"]
                result = (session.request_limit if n is None else session.request)(message, markers, 45)
                response(result, route, n)
                logged = step_logs(session.logs(markers), work, route, case)
                if n is not None:
                    row["affected"] = logged if route == "a" else output.tool_body(result)["rowsAffected"]
                rows = obs.rows(route)
                same(rows, case["after"], "操作後の確定行")
                same(obs.rows(other), [], "他経路の確定行")
                before = case["after"]
                row.update(status="共通エラー応答一致" if n is None else "PASS", committed_rows=len(rows),
                           before_match=True, after_match=True, other_empty=True)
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
    except a.Failure as exc:
        report["reason"] = str(exc)
    except KeyboardInterrupt:
        report["reason"] = "中断"
    except (TimeoutError, subprocess.TimeoutExpired):
        report["reason"] = "時間上限"
    except Exception:
        report["reason"] = "環境・通信・観測・後始末"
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
