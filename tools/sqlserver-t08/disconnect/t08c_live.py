"""レビュー後、Macで1回だけ起動する。書込みは送信状態にかかわらず再実行しない。"""
import fcntl
import json
import os
import platform
import re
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

from common import HERE, Failure, a, ab, b, now, require, t05, verify, verify_history
from control import Observer as BaseObserver
from remote_t07 import read_reply
from ddl_trace import OBSERVATIONS, validate
from early import counts_and_progress, frame_shape
from cases import Session, TOOLS, drive
from relay import Relay, tunnel_owner


class Observer(BaseObserver):
    def receive(self, cmd, timeout):
        event = self.report["observer_events"][-1]
        event.update(response_received=False, response_valid=False)
        data = read_reply(self.child.stdout, min(timeout, 12))
        event["response_received"] = True
        a.inspect_json(data, self.markers)
        require(type(data) is dict and type(data.get("ok")) is bool, "観測器応答形式")
        ok = data.pop("ok")
        reason = None
        if cmd in ("create", "cleanup") or cmd in OBSERVATIONS:
            reason = validate(cmd, data, ok, self.report)
        else:
            fields = {"startup": {"ready"}, "identity": {"spid", "match"}, "authorize": set()}
            require(cmd in fields and data.keys() == (fields[cmd] if ok else set()), "観測器固定項目")
        event["response_valid"] = True
        self.sync = True
        if not ok:
            self.rejected = True
            raise Failure(reason or "観測器・" + cmd)
        return data

    def rows(self, mode):
        return self.request(mode)["rows"]


def build(work):
    env = {k: os.environ[k] for k in ("PATH", "HOME", "TMPDIR", "GOCACHE", "GOMODCACHE", "DEVELOPER_DIR") if k in os.environ}
    env.update(GOWORK="off", GOTOOLCHAIN="local", GOPROXY="off", GOFLAGS="", GOENV="off")
    require(subprocess.check_output(["go", "version"], env=env, timeout=10).split()[2] == b"go1.27.4", "観測器Go版")
    exe = work / "observer"
    subprocess.run(["go", "build", "-mod=readonly", "-o", exe, "./tools/sqlserver-t08/disconnect/observer"],
                   cwd=HERE.parents[2], env=env, timeout=180, check=True)
    meta = subprocess.check_output(["go", "version", "-m", exe], env=env, text=True, timeout=10)
    require(any(line.split()[:3] == ["dep", "github.com/microsoft/go-mssqldb", "v1.12.0"]
                for line in meta.splitlines()), "観測器ドライバ版")
    return exe


def write_sql(work, token, object_id):
    require(re.fullmatch("[a-f0-9]{32}", token) and (object_id is None or
            type(object_id) is int and -2**31 <= object_id < 2**31 and object_id != 0), "所有ID")
    table = "##nyanql_t08c_" + token
    for name in ("first", "second"):
        raw = (HERE / (name + ".sql")).read_text().strip()
        (work / (name + ".sql")).write_text(raw.replace("T08C_ID", str(object_id) if object_id else "NULL").replace("T08C", table) + "\n")


def fixtures(work, token, port, ca, login, dbname):
    write_sql(work, token, None)
    for name in ("connection-info.sql", "connection-info.js", "encryption.sql"):
        shutil.copyfile(a.T01 / name, work / name)
    for name in ("tx_guard.js", "health.sql", "health.js", "multi.js", "shared.js"):
        shutil.copyfile(HERE / name, work / name)
    api = {"t08": {"type": "mcp", "transport": "stdio", "tools": TOOLS}, "connection_info": {"script": "connection-info.js"},
           "health": {"script": "health.js"}, "multi_case": {"script": "multi.js"},
           "shared": {"script": "shared.js"}, "second": {"sql": ["second.sql"]}, "pair": {"sql": ["first.sql", "second.sql"]}}
    (work / "api.json").write_text(json.dumps(api))
    cfg = dict(DBType="sqlserver", DBHost="127.0.0.1", DBPort=str(port), DBName=dbname, DBUser=login,
               DBPasswordEnv=b.PASSWORD, DBCAFile=str(ca), DBTrustServerCertificate=False,
               javascript_include=["tx_guard.js"], MaxOpenConnections=1, MaxIdleConnections=1, log={"EnableLogging": False, "Level": "debug"})
    (work / "config.json").write_text(json.dumps(cfg))


def inspect_stopped_output(session, work, relay, markers):
    row = session.cut_row
    early = row is not None and row.get("cut_check", {}).get("reason") == "切断前の製品stdoutデータ"
    raw = bytes(session.pending)
    failures = []
    # 一方の形式異常が他方の秘密検出を隠さないよう、回収済みの両方を検査する。
    for stream in (raw, bytes(session.errors)):
        try:
            a.inspect_private(stream.decode("utf-8", errors="replace"), markers)
        except Failure as exc:
            failures.append(str(exc))
    try:
        if early:
            classification = frame_shape(raw, row["id"], markers)
        else:
            a.inspect_private(raw, markers)
    except Failure as exc:
        failures.append(str(exc))
    try:
        logs = session.logs(markers)
    except Failure as exc:
        failures.append(str(exc))
    if failures:
        raise Failure("privacy" if "privacy" in failures else failures[0])
    if early:
        # 停止後に得た完全なフレームも診断専用。response_receivedは更新しない。
        row["early_stdout"] = dict(classification, **counts_and_progress(logs, row["case"], work),
                                   uplink_held=relay.hold_up, downlink_held=relay.hold_down,
                                   fault_cut="cut_generation" in row)


def product(work, env, relay, report, markers, setup):
    cmd = [str(b.ROOT / a.BINARY), "--config", str(work / "config.json"), "--api", str(work / "api.json"), "--mcp-server", "t08"]
    with selectors.DefaultSelector() as io, subprocess.Popen(cmd, cwd=work, env=env, stdin=subprocess.PIPE,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True) as child:
        report.update(pid=child.pid, forced=False)
        relay.pid = child.pid
        try:
            session = Session(child, io, relay)
            setup(session)
            relay.ending = True
            require(child.poll() is None, "EOF前終了")
            child.stdin.close()
            end = time.monotonic() + 8
            while io.get_map():
                session.pump(end)
            child.wait(timeout=max(0, end - time.monotonic()))
            require(child.returncode == 0 and not session.pending, "製品EOF終了")
            ab.same([e.get("msg") for e in session.logs(markers)], ["mcp_stdio_stopped"], "停止ログ")
            report.update(eof=True, privacy="PASS")
        except (Exception, KeyboardInterrupt) as exc:
            report.setdefault("reason", t05.failure(exc))
            raise
        finally:
            if child.poll() is None:
                child.kill()
                report["forced"] = True
            report.update(exit_code=child.wait(timeout=5), reaped=True)
            # 中断時も回収した出力を検査し、任意の生ログやDB値は記録しない。
            if not report.get("eof") and "session" in locals():
                try:
                    end = time.monotonic() + 3
                    while io.get_map():
                        t05.Session.pump(session, end)
                    inspect_stopped_output(session, work, relay, markers)
                except (Exception, KeyboardInterrupt) as exc:
                    report["output_inspection_failure"] = t05.failure(exc)
                    if report["output_inspection_failure"] == "privacy":
                        report["privacy"] = "FAIL"


def relay_released(report):
    parts = report.get("relay_release", {})
    return (report.get("relay_closed") is True and "relay_cleanup_failure" not in report
            and isinstance(parts, dict) and parts.keys() == {"front", "back", "listener"} and all(v is True for v in parts.values()))


def cleanup_verified(report):
    evidence = report.get("observer_cleanup", {})
    require(evidence.get("tx_safe") is True and evidence.get("connection_released") is True
            and evidence.get("pool_closed") is True and report.get("observer_reaped") is True
            and type(report.get("observer_exit")) is int and report["observer_exit"] == 0 and report.get("observer_forced") is False, "観測Tx・接続・回収未確認")
    made = any(e["command"] == "create" and e.get("ok") is True for e in report["observer_events"])
    require(evidence.get("table") in (("dropped_absent",) if made else ("not_created", "creation_absent")), "所有表の削除未確認")
    require(relay_released(report) and ("pid" not in report or report.get("reaped") is True), "中継・製品回収未確認")


def diagnose(rows):
    require(type(rows) is list and len(rows) <= 7, "診断行の上限")
    known = ((100, 7), (201, 11), (201, 22), (202, 11), (202, 22), (501, 11), (501, 22))
    counts = {f"{k}/{v}": 0 for k, v in known}
    unknown = 0
    for row in rows:
        if (type(row) is list and len(row) == 3 and all(type(n) is int for n in row)
                and tuple(row[1:]) in known):
            counts[f"{row[1]}/{row[2]}"] += 1
        else:
            unknown += 1
    return dict(observed=len(rows), exact=len(rows) < 7, known_counts=counts, other=unknown)


def diagnostic_after_stop(report, obs):
    object_id = report.get("object_id")
    if not (report.get("reaped") is True and type(report.get("exit_code")) is int
            and type(report.get("pid")) is int and report["pid"] > 0):
        skip = "製品終了・回収未確認"
    elif not relay_released(report):
        skip = "中継解放未確認"
    elif type(object_id) is not int or object_id == 0 or not -2**31 <= object_id < 2**31:
        skip = "所有ID未確認"
    elif obs is None or obs.sync is not True:
        skip = "観測器同期未確認"
    elif obs.rejected is not False:
        skip = "観測器拒否済み"
    else:
        try:
            report["diagnostic"] = diagnose(obs.rows("rows"))
        except (Exception, KeyboardInterrupt) as exc:
            report["diagnosis_failure"] = t05.failure(exc)
        return
    report["diagnostic_skipped"] = skip


def save_result(dest, report, markers):
    # 詳細に秘密値が偶然一致しても、公開できる最初の理由は独立に保持する。
    reason = report.get("reason", "結果保存未完了")
    try:
        a.inspect_private(reason, markers)
    except Failure:
        reason = "privacy"
    try:
        if b.save(dest, report, markers):
            return True
        b.save(dest, {"status": "FAIL", "reason": reason, "privacy": "FAIL",
                      "record_failure": "詳細記録を抑止"}, markers)
    except OSError:
        pass
    notice = "結果保存未完了 " + reason
    try:
        a.inspect_private(notice, markers)
        print(notice, file=sys.stderr)
    except Failure:
        pass
    return False


def run(commit):
    require(re.fullmatch("[a-f0-9]{40}", commit) and platform.system() == "Darwin" and platform.machine() == "arm64", "実行条件")
    os.umask(0o077)
    with (b.ROOT / ".t08.lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            verify_history(b.ROOT)
        except (Failure, OSError):
            print("事前確認停止：排他ロックまたは過去3回の原本を確認できません。", file=sys.stderr)
            return 1
        return _run_locked(commit)


def _run_locked(commit):
    dest = Path(tempfile.mkdtemp(prefix="t08-c-live-", dir=b.ROOT)) / "result.json"
    print("結果保存先", dest, flush=True)
    report = dict(test="T08-C", mode="live", reviewed=commit, product=a.PRODUCT, version=a.VERSION, macos=platform.mac_ver()[0],
                arch=platform.machine(), started=now(), status="FAIL", phase="資材照合", runs=[], observer_events=[], relay_events=[],
                excluded_cases=["D01", "D03", "D04"], scope="D02両経路・D05共有Tx・D06",
                privacy="未確認", cleanup="未確認", observer_forced=False)
    secret = None
    work = None
    verified = False
    try:
        report.update(verify())
        with tempfile.TemporaryDirectory(prefix="nyanql-t08c-") as tmp:
            work = Path(tmp)
            exe = build(work)
            report.update(observer_sha256=a.digest(exe), go="go1.27.4", driver="v1.12.0")
            ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT).load_verify_locations(cafile=str(t05.CA))
            require(sys.stdin.isatty() and sys.stderr.isatty(), "対話端末")
            tunnel_pid = tunnel_owner()
            secret = b.read_password()
            env = {"HOME": tmp, "GIN_MODE": "release", b.PASSWORD: secret}
            private = [b.PASSWORD, secret]
            markers = [*private, b.DB, ab.t07.t03.LOGIN]
            token = secrets.token_hex(16)
            relay = Relay(report)
            obs = None
            try:
                relay.tunnel_pid = tunnel_pid
                require(tunnel_owner() == tunnel_pid, "観測接続前の専用待受")
                fixtures(work, token, relay.port, t05.CA, ab.t07.t03.LOGIN, b.DB)
                report["phase"] = "観測器照合"
                obs = Observer([exe, token, str(t05.CA)], env, markers, report)
                require(obs.request("startup")["ready"] is True, "観測器起動")
                ident = obs.request("identity")
                require(ident["match"] is True and type(ident["spid"]) is int and 1 <= ident["spid"] <= 32767, "観測器接続先")
                report.update(observer_session=ident["spid"], observer_reference_match=True)
                def setup(session):
                    ab.handshake(session, obs, TOOLS, private, markers, report)
                    require(1 <= report["product_session"] <= 32767, "製品SPID")
                    report["phase"] = "作表"
                    object_id = obs.request("create")["object_id"]
                    require(type(object_id) is int and object_id != 0, "作表後の所有ID")
                    write_sql(work, token, object_id)
                    report.update(object_id=object_id, phase="通信断・回復")
                    drive(session, relay, obs, work, markers, report)
                product(work, env, relay, report, markers, setup)
            except (Exception, KeyboardInterrupt) as exc:
                report.setdefault("reason", t05.failure(exc))
                if report["runs"] and report["runs"][-1]["status"] == "FAIL":
                    report["runs"][-1].update(first_failure=report["reason"], ended=now())
                raise
            finally:
                try:
                    relay.close()
                except (Exception, KeyboardInterrupt) as exc:
                    report["relay_cleanup_failure"] = t05.failure(exc)
                    report.setdefault("reason", report["relay_cleanup_failure"])
                if "reason" in report:
                    diagnostic_after_stop(report, obs)
                if obs is not None:
                    try:
                        obs.close()
                        cleanup_verified(report)
                        verified = True
                    except (Exception, KeyboardInterrupt) as clean:
                        report["cleanup_failure"] = t05.failure(clean)
                        report.setdefault("reason", report["cleanup_failure"])
            require(verified, "後始末未確認")
        require(not work.exists(), "一時資材削除未確認")
        report.update(status="completed", phase="完了")
    except (Exception, KeyboardInterrupt) as exc:
        report.setdefault("reason", t05.failure(exc))
        if report["reason"] == "中断":
            report["status"] = "interrupted"
        if report["reason"] == "privacy":
            report["privacy"] = "FAIL"
    report.update(ended=now(), fixtures_removed=work is None or not work.exists())
    if verified and report["fixtures_removed"]:
        report["cleanup"] = "確認済み"
    saved = save_result(dest, report, [secret] if secret else [])
    return 0 if saved and report["status"] == "completed" else 1


if __name__ == "__main__":
    def interrupt(*_):
        raise KeyboardInterrupt
    for sig in (signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, interrupt)
    if len(sys.argv) != 2:
        sys.exit("受理済みコミットを指定してください。")
    sys.exit(run(sys.argv[1]))
