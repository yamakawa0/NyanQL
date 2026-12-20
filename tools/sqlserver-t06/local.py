"""SQLite予行でだけ使用する観測接続と旧値・退避の代替。"""
import re
import sqlite3
import time


def name(token, side, live):
    if not re.fullmatch(r"[0-9a-f]{32}", token) or side not in ("items", "audit"):
        raise ValueError("試験表名")
    return ("##" if live else "") + f"nyanql_t06_{token}_{side}"


class Local:
    def __init__(self, path, token):
        self.conn = sqlite3.connect(path, timeout=3, isolation_level=None)
        self.names = {s: name(token, s, False) for s in ("items", "audit")}
        self.owned = {}

    def object_id(self, side):
        row = self.conn.execute("SELECT rootpage FROM sqlite_master WHERE type='table' AND name=?",
                                (self.names[side],)).fetchone()
        return row[0] if row else None

    def create(self, side):
        items, audit = self.names["items"], self.names["audit"]
        self.conn.execute("BEGIN IMMEDIATE")
        try:
            if side == "items":
                self.conn.execute(f"CREATE TABLE [{items}] (id INTEGER PRIMARY KEY AUTOINCREMENT, code TEXT UNIQUE NOT NULL,"
                                  " label TEXT NOT NULL, [OUTPUT] INTEGER DEFAULT 7 NOT NULL, old_label TEXT)")
            else:
                self.conn.execute(f"CREATE TABLE [{audit}] (id INTEGER NOT NULL, code TEXT NOT NULL, prior_label TEXT NOT NULL)")
                self.conn.execute(f"""CREATE TRIGGER archive_old AFTER UPDATE ON [{items}]
                    WHEN NEW.label IN ('退避後','併用後') BEGIN
                    INSERT INTO [{audit}] VALUES (OLD.id, OLD.code, OLD.label); END""")
            identifier = self.object_id(side)
            self.conn.commit()
        finally:
            self.conn.rollback()
        self.owned[side] = identifier
        return identifier

    def rows(self, side):
        deadline = time.monotonic() + 8
        self.conn.set_progress_handler(lambda: int(time.monotonic() >= deadline), 256)
        try:
            self.conn.execute("BEGIN")
            if side not in self.owned or self.object_id(side) != self.owned[side]:
                raise ValueError("所有ID")
            label = "label" if side == "items" else "prior_label"
            return [list(r) for r in self.conn.execute(
                f"SELECT id,code,{label} FROM [{self.names[side]}] ORDER BY code,id LIMIT 5")]
        finally:
            self.conn.rollback()
            self.conn.set_progress_handler(None, 0)

    def close(self):
        try:
            self.conn.execute("BEGIN IMMEDIATE")
            for side, identifier in self.owned.items():
                if self.object_id(side) != identifier:
                    raise ValueError("所有ID")
                self.conn.execute(f"DROP TABLE [{self.names[side]}]")
                if self.object_id(side) is not None:
                    raise ValueError("表が残存")
            self.conn.commit()
        finally:
            self.conn.close()
