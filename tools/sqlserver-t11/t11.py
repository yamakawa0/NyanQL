"""T11の固定候補試験。読取りだけを行い、2種類の上限を順に適用する。"""
import base64
import fcntl
import hashlib
import json
import os
import platform
import selectors
import shutil
import signal
import ssl
import subprocess
import sys
import tempfile
import time
from pathlib import Path

from cases import HERE, cases, check_vector, json_size
from diagnostics import describe_body

ROOT = HERE.parents[1]
sys.path.insert(0, str(HERE.parent / "sqlserver-t10"))
from t10data import a, b, require, t05, t09
from t10stdio import Session as BaseSession

LIMITS = {"control": (4, 2048), "boundary": (3, 1024)}
PRIOR = {
    "t09": ("de52f687e5fd0c18f6a33af3c7131239b1215e25", "05cb781e266cd3c576ae570ec76d5404729b68fd04272302044fb5d213ed3e2d"),
    "t10": ("83c3dfb32f32026139dc0c1a6b364da188ff8a0f", "9e4343da59d4a99df99827251e3e8f7e6c19fdd26a82df9fe4e21be18025132d"),
}


class Session(BaseSession):
    """T10の送受信境界で、原因ログの親による受信順を検査する。"""

    def send(self, message, deadline):
        # 前の要求に帰属させられない親バッファのログを次の要求へ持ち越さない。
        require(not any(e["msg"] == "script_console" for e in self.events), "原因ログの先行受信")
        super().send(message, deadline)

    def log_bytes(self, chunk):
        start = len(self.events)
        super().log_bytes(chunk)  # 秘密情報・JSON・ログ水準の検査を先に行う。
        if self.mutation_row is None or self.mutation_row["send_state"] != "送信済み":
            require(not any(e["msg"] == "script_console" for e in self.events[start:]), "原因ログの先行受信")


def verify():
    hashes = t05.verify()
    for stage, (commit, digest) in PRIOR.items():
        manifest = HERE.parent / ("sqlserver-" + stage) / "assets.sha256"
        require(a.digest(manifest) == digest, "既存資材一覧")
        for line in manifest.read_text().splitlines():
            expected, name = line.split("  ", 1)
            if name == "main_test.go":
                data = subprocess.check_output(["git", "show", commit + ":" + name], cwd=ROOT)
                actual = hashlib.sha256(data).hexdigest()
            else:
                actual = a.digest(ROOT / name)
            require(actual == expected, "受理済み資材")
        hashes[stage + "_manifest"] = digest
    manifest = HERE / "assets.sha256"
    files = [ROOT / "main_test.go", HERE.parent / "sqlserver-t10/assets.sha256"]
    files.extend(p for p in HERE.rglob("*") if p.is_file() and p != manifest and "__pycache__" not in p.parts)
    lines = sorted(a.digest(p) + "  " + str(p.relative_to(ROOT)) for p in files)
    require(lines == sorted(manifest.read_text().splitlines()), "T11資材一覧")
    return dict(hashes, t11_manifest=a.digest(manifest))


def live_environment():
    # 直接liveを指定した場合も、パスワード入力前に同じMacの前提を確認する。
    def output(command):
        try:
            return subprocess.check_output(command, cwd=ROOT, text=True, timeout=20, stderr=subprocess.DEVNULL)
        except (OSError, subprocess.SubprocessError):
            raise a.Failure("実行環境の事前確認失敗") from None

    require(output(["go", "version"]) == "go version go1.27.4 darwin/arm64\n", "Go版")
    driver = output(["go", "list", "-mod=readonly", "-m", "github.com/microsoft/go-mssqldb"])
    require(driver == "github.com/microsoft/go-mssqldb v1.12.0\n", "固定ドライバ")
    require(t05.CA.is_file() and os.access(t05.CA, os.R_OK) and t05.CA.stat().st_size > 0, "専用CA")
    listing = output(["lsof", "-nP", "-a", "-c", "ssh", "-iTCP:11433", "-sTCP:LISTEN", "-Fcn"])
    command = ""
    for line in listing.splitlines():
        if line.startswith("p"):
            command = ""
        if line.startswith("c"):
            command = line[1:]
        if command == "ssh" and line == "n127.0.0.1:11433":
            return
    raise a.Failure("専用待受の照合失敗")


def fixtures(work, live, suite):
    api = {}
    for c in suite:
        name = "q_" + c.id.lower()
        (work / (name + ".sql")).write_text(c.sql + ";\n")
        api[name] = {"sql": [name + ".sql"]}
    ids = json.dumps([c.id for c in suite])
    tools = ["route_a", "route_b"]
    for tool in tools:
        source = ('const nyanAcceptedParams = {case_id:""};\n' + (HERE / "route.js").read_text()
                  + f'\nif (!{ids}.includes(nyanAllParams.case_id)) throw new Error("対象ケース");\n'
                  + f'readCase("{tool[-1]}", "q_" + nyanAllParams.case_id.toLowerCase());\n')
        (work / (tool + ".js")).write_text(source)
        api[tool] = {"script": tool + ".js"}
    cfg = dict(MaxOpenConnections=1, MaxIdleConnections=1, log={"EnableLogging": False, "Level": "debug"})
    if live:
        for n in ("connection-info.js", "connection-info.sql", "encryption.sql"):
            shutil.copyfile(a.T01 / n, work / n)
        tools.append(t05.t03.IDENTITY)
        api[t05.t03.IDENTITY] = {"script": "connection-info.js"}
        cfg.update(DBType="sqlserver", DBHost="127.0.0.1", DBPort="11433", DBName=b.DB,
                   DBUser=t05.t03.LOGIN, DBPasswordEnv=b.PASSWORD, DBCAFile=str(t05.CA),
                   DBTrustServerCertificate=False)
    else:
        cfg.update(DBType="duckdb", DBName=str(work / "offline.duckdb"))
    api["t11"] = {"type": "mcp", "transport": "stdio", "tools": tools}
    (work / "api.json").write_text(json.dumps(api))
    return cfg, tools


def check_response(reply, log, case, route, reject, markers, row):
    # エラーブロックは平文を取り得る。原文・各フィールド・埋込みJSONの秘密情報を検査し、
    # 期待拒否の判定は検査用コピーを使わず、受信した外形と固定値を直接比較する。
    a.inspect_private(json.dumps(reply, ensure_ascii=False), markers)
    blocks = reply.get("content") if isinstance(reply, dict) else None
    plain_error = False
    if isinstance(blocks, list):
        checked = []
        for block in blocks:
            if isinstance(block, dict) and block.get("type") == "text" and (
                    reply.get("isError") is True or block.get("text") == "Tool execution failed"):
                plain_error |= block.get("text") == "Tool execution failed"
                checked.append({k: v for k, v in block.items() if k != "type"})
            else:
                checked.append(block)
        a.inspect_json(dict(reply, content=checked), markers)
    else:
        a.inspect_json(reply, markers)
    messages = [e.get("message") for e in log if e.get("msg") == "script_console"]
    if plain_error and reply.get("isError") is True and reply == t05.ERROR:
        row.update(response_class="固定MCP共通エラー", partial_response=False)
        require(reject, "想定外のMCP共通エラー")
        row["cause_match"] = messages == [f"t11-{route}-q_{case.id.lower()}-{reject}"]
        require(row["cause_match"], "上限拒否原因未確認")
        row["expected_rejection"] = reject
        return
    if plain_error or isinstance(reply, dict) and reply.get("isError") is True:
        if plain_error and "structuredContent" in reply:
            describe_body(reply["structuredContent"], route, case.rows, row)
            reason = "固定エラーへの構造化データ混入"
        elif plain_error and (set(reply) - {"content", "isError"} or any(
                isinstance(block, dict) and set(block) - {"type", "text"} for block in blocks)):
            reason = "固定エラーへの余分な項目"
        else:
            reason = "不正なMCPエラー形式"
        row["response_class"] = reason
        raise a.Failure(reason)
    if not isinstance(reply, dict) or not isinstance(reply.get("structuredContent"), dict):
        row["response_class"] = "不正なMCP応答形式"
        raise a.Failure(row["response_class"])
    try:
        body = t05.output.tool_body(reply)
    except a.Failure as exc:
        reason = "MCP両表現の不一致" if str(exc) == "tool representations" else "不正なMCP応答形式"
        row["response_class"] = reason
        raise a.Failure(reason) from None
    row["representations_match"] = True
    if reject:
        row["response_class"] = "上限拒否時の成功応答"
        kind = describe_body(body, route, case.rows, row)
        raise a.Failure("上限拒否時の" + kind)
    rows = body.get("result" if route == "a" else "value")
    if isinstance(rows, list):
        row.update(observed_rows=len(rows), response_json_bytes=json_size(rows))
    want = {"success": True, "status": 200, "result": case.rows} if route == "a" else {"value": case.rows}
    t05.same(body, want, "返却行・経路別の応答")
    require(not messages, "想定外のJS進捗")
    if case.vector is not None:
        row.update(check_vector(case.vector, rows[0], require))
    elif "bin" in rows[0]:
        raw = base64.b64decode(rows[0]["bin"], validate=True)
        expected = (bytes.fromhex("00FF80") if case.id in ("D01", "D02", "D03") else
                    bytes([250]) * {"D04": 756, "D05": 769}[case.id])
        require(raw == expected, "サイズ境界のBase64復元")
        row.update(decoded_length=len(raw), bytes_match=True)


def initialize(session, tools, private, markers, live, profile):
    init = session.request(a.INIT, markers, 30)
    require(init.get("protocolVersion") == t05.output.PROTOCOL and
            init.get("serverInfo") == {"name": "t11", "version": a.VERSION} and
            isinstance(init.get("capabilities", {}).get("tools"), dict), "MCP初期化")
    session.send(b.request("notifications/initialized"), time.monotonic() + 30)
    listing = session.request(b.request("tools/list", 2), markers, 30)
    t05.check_tools(listing, tools)
    for tool in listing["tools"]:
        props = tool["inputSchema"]["properties"]
        fields = {"nyan_mode"} if tool["name"] == t05.t03.IDENTITY else {"case_id", "nyan_mode"}
        require(set(props) == fields and all(p.get("type") == "string" for p in props.values()) and
                props["nyan_mode"].get("enum") == ["", "checkOnly"], "入力スキーマ")
    logs = session.logs()
    require(logs and logs[0].get("binary_version") == a.VERSION and logs[0].get("go_version") == "go1.27.4",
            "固定ビルド")
    profile.update(initialized=True, schemas_match=True)
    if live:
        result = session.request(b.request("tools/call", 3, name=t05.t03.IDENTITY, arguments={}), private, 30)
        body = t05.output.tool_body(result)
        t05.output.identity(body, b.DB, t05.t03.LOGIN, profile)
        session_id = body["rows"][0]["session_id"]
        require(session_id <= 32767, "製品SPID")
        profile.update(spid=session_id, tls_required=True, certificate_verified_by_config=True)
        session.logs()


def drive(session, suite, name, report, markers):
    recovery = next(c for c in suite if c.id == "A01")
    for route in ("a", "b"):
        for case in suite:
            if name == "control" and not case.reject:
                continue
            reject = case.reject if name == "boundary" else ""
            steps = [(case, reject, None)]
            if reject:
                steps.append((recovery, "", case.id))
            for c, reason, recover in steps:
                number = 4 + len(report["runs"])
                row = dict(case=c.id, profile=name, route=route, sql_type=c.sql_type,
                           request_id=number, expected_rows=len(c.rows), expected_bytes=json_size(c.rows),
                           recovery_after=recover, send_state="未送信", response_received=False,
                           status="FAIL", privacy="未確認", started=a.now())
                if reason:
                    row.update(partial_response=None, response_class="判定不能")
                report["runs"].append(row)
                msg = b.request("tools/call", number, name="route_" + route, arguments={"case_id": c.id})
                session.mutation_row = row
                try:
                    reply = session.request(msg, markers, 30)
                    row["response_received"] = True
                    check_response(reply, session.logs(), c, route, reason, markers, row)
                    row.update(status="期待拒否" if reason else "PASS", privacy="PASS")
                except (Exception, KeyboardInterrupt) as exc:
                    row["first_failure"] = t05.failure(exc)
                    if row["first_failure"] == "invalid JSON":
                        row["response_class"] = "JSON解析失敗"
                    if row["first_failure"] == "privacy":
                        row["privacy"] = "FAIL"
                    raise
                finally:
                    session.mutation_row = None
                    row["ended"] = a.now()


def execute(live, commit, dest, hashes):
    report = dict(test="T11", reviewed=commit, mode="live" if live else "offline", product=a.PRODUCT,
                  version=a.VERSION, macos=platform.mac_ver()[0], arch=platform.machine(), go="go1.27.4",
                  driver="v1.12.0", started=a.now(), status="FAIL", phase="試験準備",
                  privacy="未確認", cleanup="未確認", runs=[], profiles=[], **hashes)
    work = secret = None
    try:
        work = Path(tempfile.mkdtemp(prefix="nyanql-t11-"))
        directory = str(work)
        suite = cases(live)
        cfg, tools = fixtures(work, live, suite)
        env = {"HOME": directory, "GIN_MODE": "release"}
        private = [b.PASSWORD]
        if live:
            require(sys.stdin.isatty() and sys.stderr.isatty(), "対話端末")
            ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT).load_verify_locations(cafile=str(t05.CA))
            secret = b.read_password()
            private.append(secret)
            env[b.PASSWORD] = secret
        markers = [*private, b.DB, t05.t03.LOGIN]
        for name, (n, size) in LIMITS.items():
            cfg["sqlResultLimits"] = {"maxRows": n, "maxBytes": size}
            (work / "config.json").write_text(json.dumps(cfg))
            profile = dict(name=name, max_rows=n, max_bytes=size, forced=False)
            report["profiles"].append(profile)
            report["phase"] = name + "・起動と接続先照合"
            cmd = [str(b.ROOT / a.BINARY), "--config", "config.json", "--api", "api.json", "--mcp-server", "t11"]
            with selectors.DefaultSelector() as io, subprocess.Popen(cmd, cwd=work, env=env, stdin=subprocess.PIPE,
                    stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True) as child:
                profile["pid"] = child.pid
                try:
                    session = Session(child, io, markers)
                    initialize(session, tools, private, markers, live, profile)
                    report["phase"] = name + "・照合"
                    drive(session, suite, name, report, markers)
                    session.finish()
                    profile["eof"] = True
                except (Exception, KeyboardInterrupt) as exc:
                    report["reason"] = t05.failure(exc)
                    raise
                finally:
                    if child.poll() is None:
                        child.kill()
                        profile["forced"] = True
                    profile.update(exit_code=child.wait(), reaped=True)
        report.update(status="completed", phase="完了", privacy="PASS")
    except (Exception, KeyboardInterrupt) as exc:
        report.setdefault("reason", t05.failure(exc))
        if report["reason"] == "privacy":
            report["privacy"] = "FAIL"
        if isinstance(exc, KeyboardInterrupt):
            report["status"] = "interrupted"
    finally:
        if work is not None:
            try:
                shutil.rmtree(work)
            except (Exception, KeyboardInterrupt) as exc:
                report["cleanup_failure"] = "一時資材の削除"
                report.setdefault("reason", report["cleanup_failure"])
                if report["status"] != "interrupted":
                    report["status"] = "interrupted" if isinstance(exc, KeyboardInterrupt) else "FAIL"
    report.update(ended=a.now(), fixtures_removed=work is None or not work.exists())
    if "cleanup_failure" not in report and report["fixtures_removed"] and all(p.get("reaped") for p in report["profiles"] if "pid" in p):
        report["cleanup"] = "確認済み"
    return 0 if b.save(dest, report, [secret] if secret else []) and report["status"] == "completed" else 1


def run(args):
    require((platform.system(), platform.machine()) == ("Darwin", "arm64"), "対象OS・CPU")
    os.umask(0o077)
    if args == ["offline"]:
        dest = Path(tempfile.mkdtemp(prefix="t11-offline-")) / "result.json"
        print("予行結果", dest, flush=True)
        return execute(False, None, dest, verify())
    require(len(args) == 2 and args[0] in ("preflight", "live"), "実施モード")
    t09.git_check(args[1])
    if args[0] == "preflight":
        verify()
        require(not any(b.ROOT.glob("t11-live-*")), "既存のT11実行記録")
        return 0
    with (b.ROOT / ".t11.lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise a.Failure("T11の排他ロックを取得できません") from None
        require(not any(b.ROOT.glob("t11-live-*")), "既存のT11実行記録")
        live_environment()
        hashes = verify()
        dest = Path(tempfile.mkdtemp(prefix="t11-live-", dir=b.ROOT)) / "result.json"
        print("結果保存先", dest, flush=True)
        return execute(True, args[1], dest, hashes)


if __name__ == "__main__":
    def interrupt(*_):
        raise KeyboardInterrupt
    for sig in (signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, interrupt)
    try:
        sys.exit(run(sys.argv[1:]))
    except (Exception, KeyboardInterrupt) as exc:
        sys.exit("事前確認停止 " + t05.failure(exc))
