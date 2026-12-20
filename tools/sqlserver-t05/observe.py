"""観測用接続。親は操作名と経路だけを渡し、SQLや表名を外部入力にしない。"""

import contextlib
import json
import os
import re
import select
import sqlite3
import subprocess
import time


class OwnershipError(ValueError):
    """所有を確認できない表は読み書きしない。"""


class LostSync(ValueError):
    """応答の対応が不明な観測器には次のコマンドを送らない。"""


class Rejected(ValueError):
    """観測器は失敗後、後始末だけを受け付ける。"""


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
        # 3秒のロック待ち上限に加え、読取り自体にも操作ごとの独立した期限を置く。
        deadline = time.monotonic() + 8
        self.conn.set_progress_handler(lambda: int(time.monotonic() >= deadline), 256)
        try:
            self.conn.execute("BEGIN")
            try:
                identity = self.owned.get(route)
                if identity is None or self.object_id(name) != identity:
                    raise OwnershipError
                return [list(r) for r in self.conn.execute(f"SELECT id,label FROM [{name}] ORDER BY id LIMIT 4")]
            finally:
                self.conn.rollback()
        finally:
            self.conn.set_progress_handler(None, 0)

    def close(self):
        complete = True
        try:
            for route, identity in self.owned.items():
                name = table(self.token, route, False)
                try:
                    if identity is None or self.object_id(name) != identity:
                        raise OwnershipError
                    self.conn.execute(f"DROP TABLE [{name}]")
                    if self.object_id(name) is not None:
                        complete = False
                except (OwnershipError, sqlite3.Error):
                    complete = False
        finally:
            self.conn.close()
        if not complete:
            raise ValueError("後始末未確認")


class Remote:
    def __init__(self, command, env):
        self.child = subprocess.Popen(command, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                      stderr=subprocess.DEVNULL, start_new_session=True, bufsize=0)
        self.synchronized = True
        self.rejected = False

    def request(self, command, timeout=12):
        # 応答を失った後は別コマンドの応答と取り違えない。EOFで観測器自身の期限付き後始末に移る。
        if not self.synchronized:
            raise LostSync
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
        if not isinstance(body, dict) or type(body.get("ok")) is not bool:
            raise LostSync
        self.synchronized = True
        if not body.pop("ok"):
            self.rejected = True
            raise Rejected
        return body

    def create(self, route):
        return self.request("create " + route)["object_id"]

    def rows(self, route):
        if not self.synchronized:
            raise LostSync
        if self.rejected:
            raise Rejected
        return self.request("rows " + route)["rows"]

    def close(self):
        try:
            self.request("cleanup", 20)
        finally:
            try:
                with contextlib.suppress(BrokenPipeError):
                    self.child.stdin.close()
                # EOF時は進行中の操作1件と所有表2件の後始末（各8秒）を待つ。
                self.child.wait(timeout=30)
            finally:
                if self.child.poll() is None:
                    self.child.kill()
                self.child.wait()
                self.child.stdout.close()
        if self.child.returncode != 0:
            raise ValueError("観測器終了")
