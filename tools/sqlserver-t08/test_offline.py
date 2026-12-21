"""T08固有のMCP応答・確定行および停止処理に対する合成回帰。"""
import contextlib
import copy
import json
import os
import selectors
import signal
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import offline


def reply(value):
    return {"content": [{"type": "text", "text": json.dumps(value)}], "structuredContent": value}


class CandidateChecks(unittest.TestCase):
    def test_read_rows(self):
        expected = [{"request_id": 2, "id": key, "label": "右・佐藤'O"} for key in (21, 22, 23)]
        value = {"lane": "right", "direct": expected, "nested": expected}
        offline.check_step(reply(value), [], "read_case", "right", Path("."))
        for changed in [[], expected[:-1], expected + expected[:1], list(reversed(expected)),
                        [dict(expected[0], request_id=1), *expected[1:]]]:
            for route in ("direct", "nested"):
                with self.subTest(route=route, changed=changed), self.assertRaises(offline.a.Failure):
                    offline.check_step(reply(dict(value, **{route: changed})), [], "read_case", "right", Path("."))
        inconsistent = copy.deepcopy(reply(value))
        inconsistent["content"][0]["text"] = "{}"
        with self.assertRaises(offline.a.Failure):
            offline.check_step(inconsistent, [], "read_case", "right", Path("."))

    def test_sqlite_filter_rows(self):
        # 本物のSQLiteで片方の条件だけを満たす行を読む。SQLの2Way部分だけを別引数にする。
        template = (offline.HERE / "lookup.sql").read_text()
        with contextlib.closing(sqlite3.connect(":memory:")) as conn:
            conn.execute("CREATE TABLE t08_items(id INTEGER PRIMARY KEY,label TEXT NOT NULL)")
            conn.executemany("INSERT INTO t08_items VALUES (?,?)", offline.SEED)
            for lane, ids, normal, no_in, no_label in [
                    ("left_filter", [10, 24], [10], [10, 11], [10, 24]),
                    ("right_filter", [23, 21, 22, 11], [21, 22, 23], [21, 22, 23, 24], [11, 21, 22, 23])]:
                req, _, label = offline.READ_EXPECTED[lane]
                def select(sql, inputs):
                    params = {"req": req, "label": label, **{f"id{i}": v for i, v in enumerate(inputs)}}
                    slots = ",".join(f":id{i}" for i in range(len(inputs)))
                    sql = sql.replace("/*request_id*/1", ":req").replace("/*ids*/1", slots).replace("/*label*/'x'", ":label")
                    return [r[1] for r in conn.execute(sql, params)]
                with self.subTest(lane=lane):
                    self.assertEqual(select(template, ids), normal)
                    self.assertEqual(select(template.replace("id IN (/*ids*/1) AND ", ""), ids), no_in)
                    self.assertEqual(select(template.replace(" AND label=/*label*/'x'", ""), ids), no_label)
                    self.assertEqual(select(template, [10, 24, 23, 21, 22, 11]), no_in)

    def test_durable_rows(self):
        with contextlib.closing(sqlite3.connect(":memory:")) as conn:
            conn.execute("CREATE TABLE t08_items(id INTEGER PRIMARY KEY,label TEXT NOT NULL)")
            conn.executemany("INSERT INTO t08_items VALUES (?,?)", offline.SAVED)
            offline.check_rows(conn, offline.SAVED)
            for sql in ["INSERT INTO t08_items VALUES (41,'部分保存')", "DELETE FROM t08_items WHERE id>=31",
                        "UPDATE t08_items SET label='変更' WHERE id=10"]:
                with self.subTest(sql=sql):
                    conn.execute("SAVEPOINT fault")
                    conn.execute(sql)
                    with self.assertRaises(offline.a.Failure):
                        offline.check_rows(conn, offline.SAVED)
                    conn.execute("ROLLBACK TO fault")
                    conn.execute("RELEASE fault")

    def test_duplicate_cause(self):
        step = {"level": "DEBUG", "msg": "sql_mutation_completed", "api": "pair",
                "file": "first.sql", "rows_affected": 1}
        cause = {"level": "DEBUG", "msg": "script_console", "message": "t08-sqlite-duplicate"}
        offline.check_step(offline.t05.ERROR, [step, cause], "write_case", "duplicate", Path("."))
        for logs in ([step], [cause], [dict(step, rows_affected=True), cause], [step, cause, cause]):
            with self.assertRaises(offline.a.Failure):
                offline.check_step(offline.t05.ERROR, logs, "write_case", "duplicate", Path("."))

    def test_frame_and_deadline(self):
        frame = json.dumps({"jsonrpc": "2.0", "id": 3, "result": {}}).encode() + b"\n"
        cases = [(frame * 2, "応答フレーム"), (frame.replace(b'"id": 3', b'"id": 4'), "JSON-RPC応答"),
                 (b"", "応答欠落"), (None, "時間上限"),
                 (frame.replace(b"{}", b'{"data":"t08-private-fixture"}'), "privacy")]
        for data, reason in cases:
            with self.subTest(reason=reason), selectors.DefaultSelector() as io, contextlib.ExitStack() as stack:
                # 子の出力側をパイプで模擬し、EOF・未到着を区別する。
                pipes = [os.pipe() for _ in range(2)]
                outputs = [stack.enter_context(os.fdopen(r, "rb")) for r, _ in pipes]
                writers = [stack.enter_context(os.fdopen(w, "wb", buffering=0)) for _, w in pipes]
                child = type("Peer", (), {"stdout": outputs[0], "stderr": outputs[1]})()
                session = offline.t05.Session(child, io)
                if data is not None:
                    writers[0].write(data)
                    writers[0].close()
                with patch.object(session, "send"), self.assertRaisesRegex(offline.a.Failure, reason):
                    session.request_limit({"id": 3}, offline.MARKERS, 0.05)

    def test_private_log_and_child_cleanup(self):
        children = []
        popen = subprocess.Popen

        def track(*args, **kwargs):
            child = popen(*args, **kwargs)
            children.append(child)
            return child

        # 生ログの合成秘密値は検査例外からも外す。子は標準入力のEOFまで生存する。
        script = ("import sys;sys.stdin.readline();print('t08-private-fixture',file=sys.stderr,flush=True);"
                  "print('{}',flush=True);sys.stdin.read()")
        def receive(child, io, reader, work):
            session = offline.t05.Session(child, io)
            session.send({"id": 3})
            import time
            deadline = time.monotonic() + 3
            while not session.errors:
                session.pump(deadline)
            session.logs(offline.MARKERS)

        with tempfile.TemporaryDirectory() as tmp, patch.object(offline, "drive", receive), patch.object(
                offline.subprocess, "Popen", side_effect=track):
            with self.assertRaisesRegex(offline.a.Failure, "^privacy$"):
                offline.run_candidate([sys.executable, "-I", "-c", script], Path(tmp), None)
        self.assertEqual([c.returncode for c in children], [-signal.SIGKILL])
        with self.assertRaises(ChildProcessError):
            os.waitpid(children[0].pid, os.WNOHANG)


if __name__ == "__main__":
    unittest.main()
