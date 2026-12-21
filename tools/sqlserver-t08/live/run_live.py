"""レビュー後のMac用。接続先の読取り専用照合後、同一製品でA・Bを各1回実施する。"""
import fcntl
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

import suite as s
from control import verify_cleanup

a, b, t05 = s.a, s.b, s.t05


def run_product(work, env, obs, tools, private, markers, report):
    cmd = [str(b.ROOT / a.BINARY), "--config", str(work / "config.json"), "--api", str(work / "api.json"), "--mcp-server", "t08"]
    report["phase"] = "製品起動"
    with selectors.DefaultSelector() as io, subprocess.Popen(cmd, cwd=work, env=env, stdin=subprocess.PIPE,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True) as child:
        report.update(pid=child.pid, forced=False)
        session = t05.Session(child, io)
        try:
            s.handshake(session, obs, tools, private, markers, report)
            report["phase"] = "作表"
            ids = obs.request("create")["objects"]
            s.require(type(ids) is dict and ids.keys() == {"items", "gate"} and
                      all(type(n) is int and n != 0 for n in ids.values()) and ids["items"] != ids["gate"], "所有ID")
            report["objects"] = ids
            s.write_sql(work, report["token"], ids)
            s.sequence(session, obs, work, markers, report)
            report["phase"] = "EOF・停止"
            s.require(child.poll() is None, "EOF前終了")
            child.stdin.close()
            deadline = time.monotonic() + 8
            while io.get_map():
                session.pump(deadline)
            child.wait(timeout=max(0, deadline - time.monotonic()))
            s.require(child.returncode == 0 and not session.pending, "EOF終了")
            s.same([e.get("msg") for e in session.logs(markers)], ["mcp_stdio_stopped"], "停止ログ")
            report.update(eof=True, privacy="PASS")
        except (Exception, KeyboardInterrupt) as exc:
            report.setdefault("reason", t05.failure(exc))
            raise
        finally:
            if child.poll() is None:
                child.kill()
                report["forced"] = True
            report.update(exit_code=child.wait(), reaped=True)
            if not report.get("eof"):
                try:
                    # 途中停止時も取得できた出力を検査し、原文は保存しない。
                    until = time.monotonic() + 3
                    while io.get_map():
                        session.pump(until)
                    a.inspect_private(bytes(session.pending), private)
                    logs = session.logs(markers)
                    last = report.get("runs", [])[-1:]
                    if last and last[0]["section"] == "B" and "progress" not in last[0]:
                        s.progress(logs, last[0], report["observer_session"])
                except (Exception, KeyboardInterrupt) as exc:
                    report["output_inspection_failure"] = t05.failure(exc)
                    if report["output_inspection_failure"] == "privacy":
                        report["privacy"] = "FAIL"


def run(mode):
    s.require(mode in ("live", "check"), "実行モード")
    os.umask(0o077)
    dest = Path(tempfile.mkdtemp(prefix=f"t08-{mode}-", dir=b.ROOT)) / "result.json"
    print("結果保存先", dest, flush=True)
    report = {"test": "T08-AB", "mode": mode, "product": a.PRODUCT, "version": a.VERSION, "started": a.now(),
              "macos": platform.mac_ver()[0], "arch": platform.machine(), "phase": "同一性",
              "status": "FAIL", "A": "未実施", "B": "未実施", "runs": [], "objects": {}, "observer_events": [],
              "privacy": "未確認", "cleanup": "未開始"}
    cleanup_verified = False
    work = secret = None
    try:
        s.require((platform.system(), platform.machine()) == ("Darwin", "arm64"), "対象OS・CPU")
        report.update(s.verify())
        token = report["token"] = secrets.token_hex(16)
        with tempfile.TemporaryDirectory(prefix="nyanql-t08-") as temp, (b.ROOT / ".t08.lock").open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            work = Path(temp)
            tools = s.fixtures(work, token) if mode == "live" else []
            report["phase"] = "観測器ビルド"
            exe = s.build(work)
            report.update(observer_sha256=a.digest(exe), go="go1.27.4", driver="v1.12.0")
            report["phase"] = "専用CA・非表示入力"
            ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT).load_verify_locations(cafile=str(s.t07.CA))
            s.require(sys.stdin.isatty() and sys.stderr.isatty(), "対話端末")
            secret = b.read_password()
            env = {"HOME": temp, "GIN_MODE": "release", b.PASSWORD: secret}
            private = [b.PASSWORD, secret]
            markers = [*private, b.DB, s.t07.t03.LOGIN]
            report.update(phase="観測器接続・セッション初期設定", observer_forced=False)
            obs = s.Observer([exe, token, str(s.t07.CA), mode], env, markers, report)
            try:
                report["cleanup"] = "未確認"
                s.require(obs.request("startup")["ready"] is True, "観測器準備")
                report["phase"] = "観測側の接続先照合"
                data = obs.request("identity")
                spid = data["session"]
                s.require(data["reference_match"] is True and type(spid) is int and 0 < spid <= 32767, "観測側照合")
                report.update(observer_session=spid, observer_reference_match=True)
                if mode == "live":
                    run_product(work, env, obs, tools, private, markers, report)
                else:
                    report["privacy"] = "PASS"
            except (Exception, KeyboardInterrupt) as exc:
                report.setdefault("reason", t05.failure(exc))
                if report["objects"] and obs.sync and not obs.rejected and report.get("reaped"):
                    try:
                        # 送信済み書込みを再送せず、ロックがあれば先に解放してから確認する。
                        obs.request("settle")
                        expected = s.offline.SAVED if any(r.get("step") == "good" and r["send_state"] != "未送信"
                                                         for r in report["runs"]) else s.offline.SEED
                        s.check_rows(obs, expected, report, "after_stop")
                    except (Exception, KeyboardInterrupt) as exc:
                        report["diagnosis_failure"] = t05.failure(exc)
                raise
            finally:
                try:
                    obs.close()
                    verify_cleanup(report)
                    cleanup_verified = True
                except (Exception, KeyboardInterrupt) as exc:
                    report["cleanup_failure"] = t05.failure(exc)
                    report.setdefault("reason", report["cleanup_failure"])
            report["phase"] = "観測器回収・後始末"
            s.require(cleanup_verified, "後始末未確認")
        s.require(not work.exists(), "一時資材削除未確認")
        report.update(status="completed", phase="完了")
    except (Exception, KeyboardInterrupt) as exc:
        report.setdefault("reason", t05.failure(exc))
        if report["reason"] == "privacy":
            report["privacy"] = "FAIL"
        section = report["phase"].split("/", 1)[0]
        if section in ("A", "B"):
            report[section] = "FAIL"
        if report["reason"] == "中断":
            report["status"] = "interrupted"
    report.update(ended=a.now(), fixtures_removed=work is None or not work.exists())
    if cleanup_verified and report["fixtures_removed"]:
        report["cleanup"] = "確認済み"
    saved = b.save(dest, report, [secret] if secret else [])
    return 0 if saved and report["status"] == "completed" and report["fixtures_removed"] else 1


if __name__ == "__main__":
    def interrupt(signum, frame):
        raise KeyboardInterrupt
    for sig in (signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, interrupt)
    if sys.argv[1:] not in (["live"], ["check"]):
        sys.exit("live または check を指定してください。")
    sys.exit(run(sys.argv[1]))
