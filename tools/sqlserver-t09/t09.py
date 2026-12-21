"""T09の固定候補をstdioで検査する。書込みは各キーにつき1要求とする。"""
import fcntl
import json
import os
import platform
import re
import secrets
import selectors
import signal
import ssl
import subprocess
import sys
import tempfile
import time
from pathlib import Path

from fixtures import HERE, ROOT, SHAPES, TOOLS, a, b, fixtures, require, t05, verify, write_queries
from observation import Local, Remote, build

SCHEMA_ERROR = "Tool arguments did not match the input schema"
CHECK_ERROR = {"success": False, "status": 400, "error": "id または amount の書式・範囲が不正です"}


def check_schema(reply, names):
    t05.check_tools(reply, names)
    for tool in reply["tools"]:
        name = tool["name"]
        props = tool["inputSchema"].get("properties")
        require(type(props) is dict, "入力スキーマのプロパティ")
        fields = SHAPES[TOOLS[name][1]] if name in TOOLS else {}
        require(set(props) == set(fields) | {"nyan_mode"}, "入力スキーマの項目")
        mode = props["nyan_mode"]
        require(type(mode) is dict and mode.get("type") == "string" and mode.get("enum") == ["", "checkOnly"], "予約引数の型")
        for key, default in fields.items():
            require(type(props[key]) is dict and props[key].get("type") == ("string" if type(default) is str else "integer"), "入力スキーマの型")


def check_reply(result, route, operation, case, key, markers):
    invalid = "stored_id" not in case
    if invalid:
        schema = any(type(case[k]) is not str for k in ("id", "amount"))
        if schema:
            text = SCHEMA_ERROR
            expected = {"isError": True, "content": [{"type": "text", "text": text}]}
            if result != expected or result.get("isError") is not True:
                a.inspect_json(result, markers)
                raise a.Failure("拒否応答")
            a.inspect_private(text, markers)
            return
        a.inspect_json(result, markers)
        require(result.get("isError") is True, "API検証拒否")
        expected = CHECK_ERROR if route == "a" else dict(CHECK_ERROR, error="呼出元JSの精密数値検証")
        t05.same(t05.output.tool_body({**result, "isError": False}), expected, "入力検証応答")
        return
    a.inspect_json(result, markers)
    body = t05.output.tool_body(result)
    if operation == "save":
        expected = {"write": {} if route == "a" else {"rowsAffected": 1}}
    else:
        expected_row = {"id": case["stored_id"], "amount": case["stored_amount"]}
        if operation == "read":
            rows = body.get("rows")
            require(type(rows) is list and len(rows) == 1 and type(rows[0]) is dict, "再取得行の形式")
            observed = rows[0].get("case_key")
            require(type(observed) is int and observed == key, "再取得行のキー")
            expected_row["case_key"] = key
        expected = {"js_strings": True, "rows": [expected_row]}
    t05.same(body, expected, "精密値・応答")


def compare_rows(obs, expected, record):
    rows = obs.rows()
    record.update(observed_count=len(rows), stored_match=rows == expected)
    require(record["stored_match"], "独立接続の保存値")


def drive(session, obs, work, token, names, live, private, markers, report):
    init = session.request(a.INIT, markers, 30)
    require(init.get("protocolVersion") == t05.output.PROTOCOL and
            init.get("serverInfo") == {"name": "t09", "version": a.VERSION} and
            type(init.get("capabilities", {}).get("tools")) is dict, "MCP初期化")
    session.send(b.request("notifications/initialized"))
    check_schema(session.request(b.request("tools/list", 2), markers, 30), names)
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
    write_queries(work, token, live, report["object_id"])
    committed = []
    compare_rows(obs, committed, report.setdefault("initial", {}))
    cases = a.read_json((HERE / "cases.json").read_bytes())
    control = cases[9]

    def step(route, op, key, case, recovery=False):
        name = route + "_" + op
        row = dict(case=case["name"], tool=name, key=key, recovery=recovery, started=a.now(),
                   send_state="未送信", response_received=False, status="FAIL")
        report["phase"] = name
        report["runs"].append(row)
        args = {k: (key if k == "case_key" else case[k]) for k in SHAPES[op]}
        session.mutation_row = row
        msg = b.request("tools/call", len(report["runs"]) + 3, name=name, arguments=args)
        try:
            result = session.request_limit(msg, markers, 30)
            row["response_received"] = True
            check_reply(result, route, op, case, key, markers)
            row["response_match"] = True
            session.logs(markers)
            if op == "save" and "stored_id" in case:
                committed.append([key, case["stored_id"], case["stored_amount"]])
            compare_rows(obs, committed, row)
            row["status"] = "PASS" if "stored_id" in case else "拒否一致"
        except (Exception, KeyboardInterrupt) as exc:
            row["first_failure"] = t05.failure(exc)
            raise
        finally:
            session.mutation_row = None
            row["ended"] = a.now()

    for lane, route in enumerate(("a", "b"), 1):
        for index, case in enumerate(cases, 1):
            key = lane * 100 + index
            if "stored_id" in case:
                step(route, "example", key, case)
                step(route, "save", key, case)
                step(route, "read", key, case)
            else:
                step(route, "save", key, case)
                step(route, "read", lane * 100 + 10, control, recovery=True)
    report.update(final_count=len(committed), phase="EOF・停止")
    require(session.child.poll() is None, "EOF前終了")
    session.child.stdin.close()
    deadline = time.monotonic() + 8
    while session.io.get_map():
        session.pump(deadline)
    session.child.wait(timeout=max(0, deadline - time.monotonic()))
    require(not session.pending and session.child.returncode == 0, "EOF終了")
    require([e.get("msg") for e in session.logs(markers)] == ["mcp_stdio_stopped"], "停止ログ")
    report.update(eof=True, privacy="PASS")


def git_check(commit):
    require(re.fullmatch("[0-9a-f]{40}", commit), "受理コミット")
    checks = [
        ("ブランチ", ["rev-parse", "--abbrev-ref", "HEAD"], "feature/sqlserver"),
        ("HEAD", ["rev-parse", "HEAD"], commit),
        ("追跡先名", ["rev-parse", "--abbrev-ref", "@{u}"], "origin/feature/sqlserver"),
        ("追跡先コミット", ["rev-parse", "@{u}"], commit),
        ("作業ツリー", ["status", "--porcelain"], ""),
    ]
    for label, args, want in checks:
        try:
            actual = subprocess.check_output(["git", *args], cwd=ROOT, text=True,
                                             stderr=subprocess.DEVNULL, timeout=15)
        except (OSError, subprocess.SubprocessError):
            raise a.Failure("Git・" + label + "の取得失敗") from None
        require(actual == (want + "\n" if want else ""), "Git・" + label + "の不一致")


def execute(live, commit, dest, verified=None):
    report = dict(test="T09", mode="live" if live else "offline", reviewed=commit, product=a.PRODUCT, version=a.VERSION,
                  macos=platform.mac_ver()[0], arch=platform.machine(), started=a.now(), status="FAIL", phase="資材照合",
                  observer_events=[], runs=[], cleanup="未確認", privacy="未確認")
    work = secret = None
    cleaned = False
    try:
        report.update(verify() if verified is None else verified)
        token = secrets.token_hex(16)
        with tempfile.TemporaryDirectory(prefix="nyanql-t09-") as tmp:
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
                           "--api", str(work / "api.json"), "--mcp-server", "t09"]
                report["phase"] = "製品起動・初期化"
                with selectors.DefaultSelector() as io, subprocess.Popen(command, cwd=work, env=env, stdin=subprocess.PIPE,
                        stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True) as child:
                    report.update(pid=child.pid, forced=False)
                    try:
                        drive(t05.Session(child, io), obs, work, token, names, live, private, markers, report)
                    finally:
                        if child.poll() is None:
                            child.kill()
                            report["forced"] = True
                        report.update(exit_code=child.wait(), reaped=True)
            except (Exception, KeyboardInterrupt) as exc:
                report["reason"] = t05.failure(exc)
                if report.get("object_id") and report.get("reaped") and obs.sync and not obs.rejected:
                    try:
                        rows = obs.rows()
                        report["diagnostic_count"] = len(rows)
                        known = {c["name"]: c for c in a.read_json((HERE / "cases.json").read_bytes())}
                        # 任意のDB値を転記せず、最後の正常保存と送信中の保存候補への一致だけを残す。
                        before = [[r["key"], known[r["case"]]["stored_id"], known[r["case"]]["stored_amount"]]
                                  for r in report["runs"] if r["tool"].endswith("_save") and r["status"] == "PASS"]
                        report["diagnostic_matches_prior"] = rows == before
                        last = report["runs"][-1] if report["runs"] else {}
                        case = known.get(last.get("case"), {})
                        if last.get("status") == "FAIL" and last["tool"].endswith("_save") and "stored_id" in case:
                            candidate = [last["key"], case["stored_id"], case["stored_amount"]]
                            report["diagnostic_matches_attempt"] = rows == before + [candidate]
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
        report.update(status="completed", phase="完了")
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
        dest = Path(tempfile.mkdtemp(prefix="t09-offline-")) / "result.json"
        print("予行結果", dest, flush=True)
        return execute(False, None, dest)
    require(len(args) == 2 and args[0] in ("preflight", "live"), "実施モード")
    git_check(args[1])
    if args[0] == "preflight":
        verify()
        require(not any(b.ROOT.glob("t09-live-*")), "既存のT09実行記録")
        return 0
    with (b.ROOT / ".t09.lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise a.Failure("T09の排他ロックを取得できません") from None
        require(not any(b.ROOT.glob("t09-live-*")), "既存のT09実行記録")
        verified = verify()
        dest = Path(tempfile.mkdtemp(prefix="t09-live-", dir=b.ROOT)) / "result.json"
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
