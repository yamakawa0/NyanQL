"""専有観測器との同期通信。受信値は固定分類・型検査を通してから使用する。"""
import os
import shutil
import subprocess
from pathlib import Path

from remote_t07 import read_reply
from run import Failure, require, now, inspect_json

HERE = Path(__file__).resolve().parent


def build(work):
    env = {k: os.environ[k] for k in ("PATH", "HOME", "TMPDIR", "GOCACHE", "GOMODCACHE", "DEVELOPER_DIR") if k in os.environ}
    env.update(GOWORK="off", GOTOOLCHAIN="local", GOPROXY="off", GOFLAGS="", GOENV="off")
    go = shutil.which("go")
    require(go and subprocess.check_output([go, "version"], env=env).split()[2] == b"go1.27.4", "観測器Go版")
    path = work / "observer"
    subprocess.run([go, "build", "-mod=readonly", "-o", str(path), "./tools/sqlserver-t08/live/observer"],
                   env=env, cwd=HERE.parents[2], check=True, timeout=180)
    meta = subprocess.check_output([go, "version", "-m", path], env=env, text=True)
    require(any(line.split()[:3] == ["dep", "github.com/microsoft/go-mssqldb", "v1.12.0"]
                for line in meta.splitlines()), "観測器ドライバ版")
    return path


LOCK_STATES = ("not_started", "held", "released", "begin_unconfirmed", "rollback_failed",
               "rollback_unconfirmed", "state_mismatch", "state_query_failed")
TABLE_STATES = ("not_created", "unverified", "owner_verified", "drop_committed", "dropped_absent", "absent_without_drop")


def cleanup_evidence(data):
    require(type(data) is dict and data.keys() == {"lock_state", "tables", "connection_released", "pool_closed"}
            and data["lock_state"] in LOCK_STATES and type(data["connection_released"]) is bool
            and type(data["pool_closed"]) is bool, "観測器の後始末記録")
    tables = data["tables"]
    require(type(tables) is dict and tables.keys() == {"items", "gate"}
            and all(v in TABLE_STATES for v in tables.values()), "所有表の後始末記録")
    return data


def verify_cleanup(report):
    data = cleanup_evidence(report.get("observer_cleanup"))
    require(data["connection_released"] and data["pool_closed"] and report.get("observer_reaped") is True
            and report.get("observer_exit") == 0 and report.get("observer_forced") is False, "観測接続・観測器の回収未確認")
    require("pid" not in report or report.get("reaped") is True, "製品回収未確認")
    previous = report.get("observer_lock_state", "not_started")
    expected = "released" if previous in ("held", "released") else "not_started"
    require(previous in ("held", "released", "not_started") and not report.get("release_unconfirmed")
            and data["lock_state"] == expected, "制御Txの解放未確認")
    attempts = [e for e in report["observer_events"] if e["command"] == "create" and e.get("send_state") != "未送信"]
    created = any(e.get("ok") is True for e in attempts)
    for side, state in data["tables"].items():
        if created or side in report["objects"]:
            require(state == "dropped_absent", "所有表の削除・不存在未確認")
        elif attempts:
            require(state in ("not_created", "absent_without_drop"), "作表後の状態未確認")
        else:
            require(state == "not_created", "作表前の後始末記録")


class Observer:
    def __init__(self, args, env, markers, report):
        self.report = report
        self.read_only = args[-1] == "check"
        self.markers = markers
        self.sync = False
        self.rejected = False
        self.child = subprocess.Popen(args, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                      stderr=subprocess.DEVNULL, start_new_session=True, bufsize=0)

    def receive(self, cmd, timeout):
        body = read_reply(self.child.stdout, timeout)
        inspect_json(body, self.markers)
        require(type(body) is dict and type(body.get("ok")) is bool, "観測器応答形式")
        ok = body.pop("ok")
        if cmd == "cleanup":
            require(body.keys() == {"cleanup"}, "観測器の後始末記録")
            self.report["observer_cleanup"] = cleanup_evidence(body.pop("cleanup"))
        if cmd in ("lock", "release", "settle"):
            state = body.pop("lock_state", None)
            require(state in LOCK_STATES, "制御Txの状態記録")
            previous = self.report.get("observer_lock_state", "not_started")
            if ok:
                expected = {"lock": "held", "release": "released",
                            "settle": "not_started" if previous == "not_started" else "released"}
                allowed = {"lock": ("not_started",), "release": ("held",), "settle": ("not_started", "held", "released")}
                require(previous in allowed[cmd] and state == expected[cmd], "制御Txの状態遷移")
            self.report["observer_lock_state"] = state
            self.report["observer_events"][-1]["lock_state"] = state
        if not ok:
            if cmd == "cleanup":
                cause = "cleanup"
            else:
                expected = ("config", "connect", "setup") if cmd == "startup" else ("command",)
                cause = body.get("stage")
                require(body.keys() == {"stage"} and cause in expected, "観測器の未知の原因")
            self.sync = True
            self.rejected = True
            raise Failure("観測器・" + cause)
        fields = {"startup": {"ready"}, "identity": {"session", "reference_match"},
                  "create": {"objects"}, "rows": {"rows"}}
        require(body.keys() == fields.get(cmd, set()), "観測器応答項目")
        self.sync = True
        return body

    def request(self, cmd):
        verb = cmd.split()[0]
        event = {"command": verb, "at": now(), "send_state": "未送信"}
        self.report["observer_events"].append(event)
        try:
            if self.read_only:
                require(cmd in ("startup", "identity", "cleanup"), "読み取り専用診断の対象外")
            if verb != "startup":
                require(self.sync, "観測器同期不明")
                require(not self.rejected or verb == "cleanup", "観測器停止後の要求")
                self.sync = False
                data = cmd.encode("ascii") + b"\n"
                event["send_state"] = "不明"
                require(self.child.stdin.write(data) == len(data), "観測器送信不明")
                event["send_state"] = "送信済み"
            result = self.receive(verb, 30 if verb in ("startup", "cleanup") else 12)
            event["ok"] = True
            return result
        except (Failure, OSError, KeyboardInterrupt) as exc:
            cause = str(exc) if isinstance(exc, Failure) else ("中断" if isinstance(exc, KeyboardInterrupt) else "観測器通信異常")
            event.update(ok=False, reason=cause)
            if cause == "privacy":
                self.report["privacy"] = "FAIL"
            if verb in ("release", "settle"):
                self.report.setdefault("release_unconfirmed", verb)
            if isinstance(exc, OSError):
                raise Failure(cause) from None
            raise
        finally:
            event["ended"] = now()

    def close(self):
        try:
            self.request("cleanup")
        finally:
            try:
                try:
                    self.child.stdin.close()
                except BrokenPipeError:
                    pass
                self.child.wait(timeout=40)
            finally:
                if self.child.poll() is None:
                    self.child.kill()
                    self.report["observer_forced"] = True
                self.report.update(observer_exit=self.child.wait(), observer_reaped=True)
                self.child.stdout.close()
        require(self.child.returncode == 0, "観測器終了・接続解放")
