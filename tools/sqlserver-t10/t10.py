"""T10固定候補の保存・再取得をstdio経由で1要求ずつ実行する。"""
import fcntl
import json
import os
import platform
import secrets
import selectors
import signal
import ssl
import subprocess
import sys
import tempfile
import time
from pathlib import Path

from t10data import (CASES, FIELDS, a, b, expected, expand, fingerprint, fixtures,
                     known_row, queries, require, t05, t09, verify)
from t10observer import Local, Remote, build


class Session(t05.Session):
    def __init__(self, child, io):
        super().__init__(child, io)
        self.max_frame = 0
        self.stderr_size = 0

    def pump(self, deadline):
        prior = len(self.errors)
        super().pump(deadline)
        self.max_frame = max(self.max_frame, len(self.pending))
        self.stderr_size += len(self.errors) - prior
        require(self.stderr_size <= a.MAX_STREAM_BYTES, "stderr累計上限")


def check_reply(result, route, op, key, value, markers):
    a.inspect_json(result, markers)
    if op == "save":
        want = {"write": {} if route == "a" else {"rowsAffected": 1}}
    else:
        kind = {str: "string", bool: "boolean", int: "number", type(None): "null"}[type(value)]
        want = {"row": {"case_key": key, "cell": value}, "js_type": kind}
    t05.same(t05.output.tool_body(result), want, "返却行・型・値")


def compare_rows(obs, committed, record):
    actual = obs.rows()
    record.update(observed_count=actual[0], stored_match=actual == fingerprint(committed))
    require(record["stored_match"], "独立接続の保存値")


def drive(session, obs, work, token, names, live, private, markers, report):
    init = session.request(a.INIT, markers, 30)
    require(init.get("protocolVersion") == t05.output.PROTOCOL and
            init.get("serverInfo") == {"name": "t10", "version": a.VERSION} and
            type(init.get("capabilities", {}).get("tools")) is dict, "MCP初期化")
    session.send(b.request("notifications/initialized"))
    listing = session.request(b.request("tools/list", 2), markers, 30)
    t05.check_tools(listing, names)
    for tool in listing["tools"]:
        fields = {} if tool["name"] == t05.t03.IDENTITY else FIELDS[tool["name"].split("_")[1]]
        props = tool["inputSchema"].get("properties")
        require(type(props) is dict and set(props) == set(fields) | {"nyan_mode"}, "入力スキーマの項目")
        for field, default in fields.items():
            require(props[field].get("type") == ("integer" if type(default) is int else "string"), "業務引数の型")
        require(props["nyan_mode"].get("type") == "string" and props["nyan_mode"].get("enum") == ["", "checkOnly"], "予約引数の型")
    report.update(initialized=True, schemas_match=True)
    log = session.logs(markers)
    require(log and log[0].get("binary_version") == a.VERSION and log[0].get("go_version") == "go1.27.4", "固定ビルド")
    if live:
        report["phase"] = "両接続の照合"
        result = session.request(b.request("tools/call", 3, name=t05.t03.IDENTITY, arguments={}), private, 30)
        body = t05.output.tool_body(result)
        t05.output.identity(body, b.DB, t05.t03.LOGIN, report)
        spid = body["rows"][0]["session_id"]
        require(spid <= 32767 and spid != report["observer_session"], "両セッションの独立性")
        obs.request(f"authorize {spid}")
        report.update(product_session=spid, tls_required=True, certificate_verified_by_config=True)
    report["phase"] = "作表"
    report["object_id"] = obs.create()
    queries(work, token, live, report["object_id"])
    committed = []
    compare_rows(obs, committed, report.setdefault("initial", {}))
    for lane, route in enumerate(("a", "b"), 1):
        for i, case in enumerate(CASES, 1):
            key = lane * 100 + i
            for op in ("save", "read"):
                name = route + "_" + op
                record = dict(case=case["id"], key=key, tool=name, started=a.now(), status="FAIL",
                              send_state="未送信", response_received=False)
                report["phase"] = name
                report["runs"].append(record)
                args = {"case_key": key, "column": case["column"]}
                if op == "save":
                    args["payload"] = json.dumps(expand(case["input"]), ensure_ascii=False)
                session.mutation_row = record
                try:
                    msg = b.request("tools/call", len(report["runs"]) + 3, name=name, arguments=args)
                    result = session.request_limit(msg, markers, 30)
                    record["response_received"] = True
                    check_reply(result, route, op, key, expected(case, live), markers)
                    record["response_match"] = True
                    session.logs(markers)
                    if op == "save":
                        committed.append(known_row(key, case, live))
                    compare_rows(obs, committed, record)
                    record["status"] = "PASS"
                except (Exception, KeyboardInterrupt) as exc:
                    record["first_failure"] = t05.failure(exc)
                    raise
                finally:
                    session.mutation_row = None
                    record["ended"] = a.now()
    report.update(final_count=len(committed), phase="EOF・停止")
    require(session.child.poll() is None, "EOF前終了")
    session.child.stdin.close()
    deadline = time.monotonic() + 8
    while session.io.get_map():
        session.pump(deadline)
    session.child.wait(timeout=max(0, deadline - time.monotonic()))
    require(not session.pending and session.child.returncode == 0, "EOF終了")
    require([e.get("msg") for e in session.logs(markers)] == ["mcp_stdio_stopped"], "停止ログ")
    report.update(eof=True, stdout_bytes=session.stdout_size, stderr_bytes=session.stderr_size, max_frame=session.max_frame)

def execute(live, commit, dest, verified=None):
    report = dict(test="T10", mode="live" if live else "offline", reviewed=commit, product=a.PRODUCT, version=a.VERSION,
                  macos=platform.mac_ver()[0], arch=platform.machine(), started=a.now(), status="FAIL", phase="資材照合",
                  observer_events=[], runs=[], cleanup="未確認", privacy="未確認")
    work = secret = None
    cleaned = False
    try:
        report.update(verify() if verified is None else verified)
        token = secrets.token_hex(16)
        with tempfile.TemporaryDirectory(prefix="nyanql-t10-") as tmp:
            work = Path(tmp)
            names = fixtures(work, token, live)
            env = {"HOME": tmp, "GIN_MODE": "release"}
            private = [b.PASSWORD]
            if live:
                report["phase"] = "観測器ビルド・接続準備"
                exe = build(work)
                report.update(observer_sha256=a.digest(exe), go="go1.27.4", driver="v1.12.0")
                require(sys.stdin.isatty() and sys.stderr.isatty(), "対話端末")
                ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT).load_verify_locations(cafile=str(t05.CA))
                secret = b.read_password()
                private.append(secret)
                env[b.PASSWORD] = secret
            markers = [*private, b.DB, t05.t03.LOGIN]
            obs = Remote([exe, token, str(t05.CA)], env, markers, report) if live else Local(work, token)
            try:
                if live:
                    obs.request("startup")
                    report["observer_session"] = obs.request("identity")["spid"]
                command = [str(b.ROOT / a.BINARY), "--config", str(work / "config.json"),
                           "--api", str(work / "api.json"), "--mcp-server", "t10"]
                report["phase"] = "製品起動・初期化"
                with selectors.DefaultSelector() as io, subprocess.Popen(command, cwd=work, env=env, stdin=subprocess.PIPE,
                        stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True) as child:
                    report.update(pid=child.pid, forced=False)
                    try:
                        drive(Session(child, io), obs, work, token, names, live, private, markers, report)
                    finally:
                        if child.poll() is None:
                            child.kill()
                            report["forced"] = True
                        report.update(exit_code=child.wait(), reaped=True)
            except (Exception, KeyboardInterrupt) as exc:
                report["reason"] = t05.failure(exc)
                if report.get("object_id") and report.get("reaped") and obs.sync and not obs.rejected:
                    try:
                        actual = obs.rows()
                        known = {c["id"]: c for c in CASES}
                        before = [known_row(r["key"], known[r["case"]], live) for r in report["runs"]
                                  if r["tool"].endswith("_save") and r["status"] == "PASS"]
                        report.update(diagnostic_count=actual[0], diagnostic_matches_prior=actual == fingerprint(before))
                        last = report["runs"][-1] if report["runs"] else {}
                        if last.get("status") == "FAIL" and last["tool"].endswith("_save"):
                            attempted = known_row(last["key"], known[last["case"]], live)
                            report["diagnostic_matches_attempt"] = actual == fingerprint(before + [attempted])
                    except (Exception, KeyboardInterrupt) as diag:
                        report["diagnostic_failure"] = t05.failure(diag)
                else:
                    report["diagnostic_skipped"] = "所有・同期・製品回収の前提不足"
                raise
            finally:
                try:
                    if live and report.get("pid") and not report.get("reaped"):
                        obs.sync = False
                    obs.close()
                    cleaned = True
                except (Exception, KeyboardInterrupt) as exc:
                    report["cleanup_failure"] = t05.failure(exc)
            require(cleaned, "後始末未確認")
        require(not work.exists(), "一時資材の削除")
        report.update(status="completed", phase="完了", privacy="PASS")
    except (Exception, KeyboardInterrupt) as exc:
        report.setdefault("reason", t05.failure(exc))
        if report["reason"] == "privacy":
            report["privacy"] = "FAIL"
        if report["reason"] == "中断":
            report["status"] = "interrupted"
    report.update(ended=a.now(), fixtures_removed=work is None or not work.exists())
    if cleaned and report["fixtures_removed"]:
        report["cleanup"] = "確認済み"
    saved = b.save(dest, report, [secret] if secret else [])
    return 0 if saved and report["status"] == "completed" else 1


def run(args):
    require(platform.system() == "Darwin" and platform.machine() == "arm64", "対象OS・CPU")
    os.umask(0o077)
    if args == ["offline"]:
        dest = Path(tempfile.mkdtemp(prefix="t10-offline-")) / "result.json"
        print("予行結果", dest, flush=True)
        return execute(False, None, dest)
    require(len(args) == 2 and args[0] in ("preflight", "live"), "実施モード")
    t09.git_check(args[1])
    if args[0] == "preflight":
        verify()
        require(not any(b.ROOT.glob("t10-live-*")), "既存のT10実行記録")
        return 0
    with (b.ROOT / ".t10.lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise a.Failure("T10の排他ロックを取得できません") from None
        require(not any(b.ROOT.glob("t10-live-*")), "既存のT10実行記録")
        verified = verify()
        dest = Path(tempfile.mkdtemp(prefix="t10-live-", dir=b.ROOT)) / "result.json"
        print("結果保存先", dest, flush=True)
        return execute(True, args[1], dest, verified)


if __name__ == "__main__":
    def interrupt(*_):
        raise KeyboardInterrupt
    for sig in (signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, interrupt)
    try:
        sys.exit(run(sys.argv[1:]))
    except (Exception, KeyboardInterrupt) as exc:
        sys.exit("事前確認停止 " + t05.failure(exc))
