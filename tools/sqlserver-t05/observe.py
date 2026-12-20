"""観測用接続。親は操作名と経路だけを渡し、SQLや表名を外部入力にしない。"""

import contextlib
import json
import os
import re
import select
import sqlite3
import subprocess
import time


def table(token, route, live):
    if not re.fullmatch(r"[0-9a-f]{32}", token) or route not in ("a", "b"):
        raise ValueError("一時表識別子")
    return ("##" if live else "") + f"nyanql_t05_{token}_{route}"


class Local:
    def __init__(self, path, token):
        self.conn = sqlite3.connect(path, timeout=3, isolation_level=None)
        self.token = token
        self.owned = {}

    def object_id(self, name):
        row = self.conn.execute("SELECT rootpage FROM sqlite_master WHERE type='table' AND name=?", (name,)).fetchone()
        return row[0] if row else None

    def create(self, route):
        name = table(self.token, route, False)
        self.conn.execute(f"CREATE TABLE [{name}] (id INTEGER PRIMARY KEY, label TEXT NOT NULL)")
        self.owned[route] = self.object_id(name)
        return self.owned[route]

    def rows(self, route):
        name = table(self.token, route, False)
        if self.object_id(name) != self.owned[route]:
            raise ValueError("所有確認")
        return [list(r) for r in self.conn.execute(f"SELECT id,label FROM [{name}] ORDER BY id LIMIT 4")]

    def close(self):
        try:
            for route, identity in self.owned.items():
                name = table(self.token, route, False)
                if identity is None or self.object_id(name) != identity:
                    raise ValueError("所有確認")
                self.conn.execute(f"DROP TABLE [{name}]")
                if self.object_id(name) is not None:
                    raise ValueError("削除確認")
        finally:
            self.conn.close()


class Remote:
    def __init__(self, command, env):
        self.child = subprocess.Popen(command, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                      stderr=subprocess.DEVNULL, start_new_session=True, bufsize=0)
        self.synchronized = True

    def request(self, command, timeout=12):
        # 応答を失った後は別コマンドの応答と取り違えない。EOFで観測器自身の期限付き後始末に移る。
        if not self.synchronized:
            raise ValueError("観測器応答不明")
        self.synchronized = False
        self.child.stdin.write(command.encode("ascii") + b"\n")
        line = bytearray()
        deadline = time.monotonic() + timeout
        while not line.endswith(b"\n"):
            if not select.select([self.child.stdout], [], [], max(0, deadline - time.monotonic()))[0]:
                raise TimeoutError
            chunk = os.read(self.child.stdout.fileno(), 4096)
            if not chunk or len(line) + len(chunk) > 8192:
                raise ValueError("観測器通信")
            line.extend(chunk)
        body = json.loads(line)
        self.synchronized = True
        if body.pop("ok") is not True:
            raise ValueError("観測操作失敗")
        return body

    def create(self, route):
        return self.request("create " + route)["object_id"]

    def rows(self, route):
        return self.request("rows " + route)["rows"]

    def close(self):
        try:
            self.request("cleanup", 20)
        finally:
            try:
                with contextlib.suppress(BrokenPipeError):
                    self.child.stdin.close()
                self.child.wait(timeout=20)
            finally:
                if self.child.poll() is None:
                    self.child.kill()
                self.child.wait()
                self.child.stdout.close()
        if self.child.returncode != 0:
            raise ValueError("観測器終了")
