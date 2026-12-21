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
        if not body.pop("ok"):
            expected = {"startup": ("config", "connect", "setup"), "cleanup": ("cleanup",)}.get(cmd, ("command",))
            cause = "cleanup" if cmd == "cleanup" and not body else body.get("stage")
            require(cause in expected and (not body or body.keys() == {"stage"}), "観測器の未知の原因")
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
