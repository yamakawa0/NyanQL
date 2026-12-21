"""T07観測器の固定診断と同期通信。診断用の匿名ファイルは回収完了まで親が所有する。"""
import json
import os
import select
import subprocess
import tempfile
import time

from observe import Remote as BaseRemote
from run import Failure, now

STAGES = frozenset("startup validate config open connect session_setup identity_received identity_sql identity_validate "
                   "respond independence create rows cleanup conn_release pool_release".split())
CAUSES = frozenset("configuration ca_read tcp_refused network deadline canceled tls authentication_18456 database_access "
                   "session_setup_failed identity_sql_failed db_mismatch login_mismatch version_mismatch edition_mismatch "
                   "compatibility_mismatch spid_invalid cleanup_failed respond_failed response_pipe unclassified".split())
TRACE_LIMIT = 65536


def unique_fields(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise Failure("応答構造不正")
        result[key] = value
    return result


def read_reply(stream, timeout):
    deadline = time.monotonic() + timeout
    line = bytearray()
    while not line.endswith(b"\n"):
        if not select.select([stream], [], [], max(0, deadline - time.monotonic()))[0]:
            raise Failure("応答期限超過")
        data = os.read(stream.fileno(), 4096)
        if not data:
            raise Failure("応答EOF")
        line.extend(data)
        if len(line) > 8192 or b"\n" in line[:-1]:
            raise Failure("応答構造不正")
    try:
        return json.loads(line, object_pairs_hook=unique_fields)
    except (ValueError, RecursionError):
        raise Failure("不正JSON") from None


def validate(body, verb):
    if type(body) is not dict or type(body.get("ok")) is not bool:
        raise Failure("応答構造不正")
    keys = {"ok"}
    if body["ok"]:
        keys.update({"identity": ("reference_match", "session"), "create": ("object_id",),
                     "rows": ("rows",)}.get(verb, ()))
    if body.keys() != keys:
        raise Failure("応答構造不正")
    if body["ok"] and verb == "identity":
        if type(body["reference_match"]) is not bool or type(body["session"]) is not int:
            raise Failure("応答構造不正")
    if body["ok"] and verb == "create" and type(body["object_id"]) is not int:
        raise Failure("応答構造不正")
    if body["ok"] and verb == "rows" and type(body["rows"]) is not list:
        raise Failure("応答構造不正")


def read_trace(file, report):
    data = os.pread(file.fileno(), TRACE_LIMIT + 1, 0)
    events = report["observer_events"] = []
    if len(data) > TRACE_LIMIT:
        return False
    for line in data.splitlines():
        try:
            item = json.loads(line)
            if type(item) is not list or len(item) != 4:
                return False
            stage, state, cause, us = item
            if not all(type(v) is str for v in (stage, state, cause)) or stage not in STAGES:
                return False
            if state not in ("start", "ok", "fail") or (cause not in CAUSES if state == "fail" else cause != ""):
                return False
            if type(us) is not int or us < 0 or us > 2**63-1 or (events and us < events[-1]["elapsed_us"]):
                return False
        except (ValueError, RecursionError):
            return False
        event = {"stage": stage, "state": state, "elapsed_us": us}
        if state == "fail":
            event["cause"] = cause
            report.setdefault("observer_first_failure", {"stage": stage, "cause": cause})
        events.append(event)
    return bool(events and data.endswith(b"\n") and events[0]["stage"] == "startup" and events[0]["state"] == "ok")


def completed_trace(report, mode):
    # 通信成功時も必須段階の欠落を見逃さない。停止時は得られた接頭部分だけを残す。
    steps = ["startup", "validate", "config", "open", "connect", "session_setup", "identity_received",
             "identity_sql", "identity_validate", "respond"]
    if mode == "live":
        steps += ["independence", "respond", "create", "respond"] + ["rows", "respond"] * 28
    steps += ["cleanup", "respond", "conn_release", "pool_release"]
    expected = []
    for stage in steps:
        if stage not in ("startup", "identity_received"):
            expected.append((stage, "start"))
        expected.append((stage, "ok"))
    return report.get("observer_trace_valid") is True and expected == [
        (event["stage"], event["state"]) for event in report["observer_events"]]


class Remote(BaseRemote):
    def __init__(self, command, env, report, *, read_only):
        self.read_only = read_only
        self.report = report
        self.synchronized = True
        self.rejected = False
        self.trace = tempfile.TemporaryFile()
        fd = self.trace.fileno()
        report["observer_launch_started"] = now()
        try:
            self.child = subprocess.Popen(command, env={**env, "T07_DIAGNOSTIC_FD": str(fd)}, pass_fds=(fd,),
                                          stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                                          start_new_session=True, bufsize=0)
        except OSError:
            self.trace.close()
            raise Failure("観測器の起動失敗") from None
        except BaseException:
            self.trace.close()
            raise

    def request(self, command, timeout=12):
        verb = command.split()[0]
        if verb not in ("identity", "authorize", "create", "rows", "cleanup"):
            raise Failure("観測コマンド不正")
        if self.read_only and command not in ("identity", "cleanup"):
            raise Failure("接続診断の対象外")
        state = "未送信"
        try:
            if not self.synchronized:
                raise Failure("観測器同期不明")
            self.synchronized = False
            if self.child.poll() is not None:
                raise Failure("送信前に観測器終了")
            payload = command.encode("ascii") + b"\n"
            state = "不明"
            try:
                if self.child.stdin.write(payload) != len(payload):
                    raise Failure("送信時パイプ切断")
            except OSError:
                raise Failure("送信時パイプ切断") from None
            state = "送信済み"
            try:
                body = read_reply(self.child.stdout, timeout)
            except OSError:
                raise Failure("応答読取り時パイプ切断") from None
            validate(body, verb)
            self.synchronized = True
            if not body.pop("ok"):
                self.rejected = True
                raise Failure("観測器が明示的に拒否")
            return body
        except Failure as exc:
            key = "observer_cleanup_io" if verb == "cleanup" else "observer_first_io_failure"
            self.report.setdefault(key, {"command": verb, "send_state": state, "cause": str(exc)})
            raise

    def close(self):
        try:
            super().close()
        finally:
            try:
                self.report["observer_trace_valid"] = read_trace(self.trace, self.report)
            finally:
                self.trace.close()
