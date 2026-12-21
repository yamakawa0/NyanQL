"""観測器応答は構造を検査してから同期済みにする。保存値の一致は呼出元で判定する。"""
import os
import sqlite3
import subprocess
import sys

from fixtures import HERE, ROOT, a, require, table
sys.path[:0] = [str(HERE.parent / "sqlserver-t07"), str(HERE.parent / "sqlserver-t08/live")]
from control import Observer as BaseObserver
from remote_t07 import read_reply


def build(work):
    exe = work / "observer"
    env = {key: os.environ[key] for key in ("PATH", "HOME", "TMPDIR", "GOCACHE", "GOMODCACHE", "DEVELOPER_DIR") if key in os.environ}
    env.update(GOTOOLCHAIN="local", GOPROXY="off", GOWORK="off", GOENV="off", GOFLAGS="")
    require(subprocess.check_output(["go", "version"], env=env).split()[2:] == [b"go1.27.4", b"darwin/arm64"], "観測器Go版")
    subprocess.run(["go", "build", "-mod=readonly", "-o", exe, "./tools/sqlserver-t09/observer"],
                   cwd=ROOT, env=env, timeout=180, check=True)
    meta = subprocess.check_output(["go", "version", "-m", exe], env=env, text=True)
    require(any(line.split()[:3] == ["dep", "github.com/microsoft/go-mssqldb", "v1.12.0"]
                for line in meta.splitlines()), "観測器ドライバ版")
    return exe


def validate_rows(rows):
    require(type(rows) is list and len(rows) <= 25 and all(
        type(r) is list and len(r) == 3 and type(r[0]) is int and
        all(type(v) is str and len(v) <= 64 for v in r[1:]) for r in rows), "観測行の形式")


class Remote(BaseObserver):
    def receive(self, cmd, timeout):
        data = read_reply(self.child.stdout, timeout)
        a.inspect_json(data, self.markers)
        require(type(data) is dict and type(data.get("ok")) is bool, "観測器応答")
        ok = data.pop("ok")
        if cmd == "cleanup":
            fields = {"absent", "connection_released", "pool_closed"}
            require(data.keys() == fields and all(type(v) is bool for v in data.values()), "後始末の応答")
            require(not ok or data["connection_released"] and data["pool_closed"] and
                    (not self.report.get("object_id") or data["absent"]), "後始末の証跡")
            self.report["observer_cleanup"] = data
        elif ok:
            fields = {"startup": {"ready"}, "identity": {"match", "spid"}, "authorize": set(),
                      "create": {"object_id"}, "rows": {"spid", "rows"}}
            require(data.keys() == fields[cmd], "観測器応答項目")
            if cmd == "startup":
                require(data["ready"] is True, "観測器起動")
            if cmd in ("rows", "identity"):
                spid = data["spid"]
                require(type(spid) is int and 1 <= spid <= 32767, "観測器SPID")
                if cmd == "rows":
                    require(spid == self.report["observer_session"], "観測器SPID変更")
                    validate_rows(data["rows"])
                else:
                    require(data["match"] is True, "観測器接続先")
            if cmd == "create":
                oid = data["object_id"]
                require(type(oid) is int and oid != 0 and -2**31 <= oid < 2**31, "所有ID")
        else:
            require(not data, "観測器拒否応答")
        self.sync = True
        if not ok:
            self.rejected = True
            raise a.Failure("観測器・" + cmd)
        return data

    def create(self):
        return self.request("create")["object_id"]

    def rows(self):
        return self.request("rows")["rows"]


class Local:
    def __init__(self, work, token):
        self.conn = sqlite3.connect(work / "offline.sqlite", isolation_level=None)
        self.name = table(token, False)
        self.owner = None
        self.sync = True
        self.rejected = False

    def object_id(self):
        return self.conn.execute("SELECT rootpage FROM sqlite_master WHERE type='table' AND name=?", (self.name,)).fetchone()

    def create(self):
        require(self.object_id() is None, "予行表が既存")
        self.conn.execute(f"CREATE TABLE [{self.name}] (case_key INTEGER PRIMARY KEY, precise_id TEXT NOT NULL, amount TEXT NOT NULL)")
        self.owner = self.object_id()
        return self.owner[0]

    def rows(self):
        require(self.owner is not None and self.object_id() == self.owner, "予行表の所有照合")
        rows = [list(r) for r in self.conn.execute(f"SELECT case_key,precise_id,amount FROM [{self.name}] ORDER BY case_key LIMIT 25")]
        validate_rows(rows)
        return rows

    def close(self):
        try:
            if self.owner is not None:
                require(self.object_id() == self.owner, "予行表の所有照合")
                self.conn.execute(f"DROP TABLE [{self.name}]")
                require(self.object_id() is None, "予行表の不存在")
        finally:
            self.conn.close()
