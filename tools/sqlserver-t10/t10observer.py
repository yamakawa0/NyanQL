"""観測器の応答は短い固定長ダイジェストだけを渡す。"""
import os
import re
import subprocess

from t10data import COLUMNS, ROOT, a, fingerprint, require, sqlite_type, t09, table
from observation import read_reply


def build(work):
    exe = work / "observer"
    env = {k: os.environ[k] for k in ("PATH", "HOME", "TMPDIR", "GOCACHE", "GOMODCACHE", "DEVELOPER_DIR") if k in os.environ}
    env.update(GOTOOLCHAIN="local", GOPROXY="off", GOWORK="off", GOENV="off", GOFLAGS="")
    require(subprocess.check_output(["go", "version"], env=env).split()[2:] == [b"go1.27.4", b"darwin/arm64"], "観測器Go版")
    subprocess.run(["go", "build", "-mod=readonly", "-o", exe, "./tools/sqlserver-t10/observer/cmd"],
                   cwd=ROOT, env=env, timeout=180, check=True)
    meta = subprocess.check_output(["go", "version", "-m", exe], env=env, text=True)
    require(any(line.split()[:3] == ["dep", "github.com/microsoft/go-mssqldb", "v1.12.0"]
                for line in meta.splitlines()), "観測器ドライバ版")
    return exe


class Remote(t09.Remote):
    def receive(self, cmd, timeout):
        if cmd != "rows":
            return super().receive(cmd, timeout)
        data = read_reply(self.child.stdout, timeout)
        a.inspect_json(data, self.markers)
        require(type(data) is dict and type(data.get("ok")) is bool, "観測応答")
        if data == {"ok": False}:
            self.sync = True
            self.rejected = True
            raise a.Failure("観測器・rows")
        require(data["ok"] and set(data) == {"ok", "spid", "count", "digest"} and
                type(data["spid"]) is int and data["spid"] == self.report["observer_session"] and
                type(data["count"]) is int and 0 <= data["count"] <= 100 and
                type(data["digest"]) is str and re.fullmatch("[0-9a-f]{64}", data["digest"]), "観測応答の形式・SPID")
        self.sync = True
        return data

    def rows(self):
        data = self.request("rows")
        return data["count"], data["digest"]


class Local(t09.Local):
    def __init__(self, work, token):
        super().__init__(work, token)
        self.name = table(token, False)

    def create(self):
        require(self.object_id() is None, "予行表が既存")
        decl = ", ".join(f"[{col}] {sqlite_type(col)}" for col in sorted(COLUMNS))
        self.conn.execute(f"CREATE TABLE [{self.name}] (case_key INTEGER PRIMARY KEY, {decl})")
        self.owner = self.object_id()
        return self.owner[0]

    def rows(self):
        require(self.owner is not None and self.object_id() == self.owner, "予行表の所有照合")
        cols = ",".join(f"[{col}]" for col in sorted(COLUMNS))
        rows = self.conn.execute(f"SELECT case_key,{cols} FROM [{self.name}] ORDER BY case_key LIMIT 101").fetchall()
        require(len(rows) <= 100, "観測行数上限")
        for row in rows:
            require(type(row[0]) is int, "予行の主キー型")
            for col, value in zip(sorted(COLUMNS), row[1:]):
                if value is None:
                    continue
                if col in ("b", "n"):
                    require(type(value) is int and (col != "b" or value in (0, 1)), "予行の整数・BIT保存型")
                else:
                    require(type(value) is str, "予行の文字列保存型")
        return fingerprint(rows)
