"""T12-Aの固定期待と失敗停止条件。実接続は使わない。"""
import json
import sqlite3
import unittest
from contextlib import closing
from unittest.mock import patch

import offline as o


def reply(rows):
    body = {"rows": rows}
    return {"structuredContent": body, "content": [{"type": "text", "text": json.dumps(body)}]}


class Checks(unittest.TestCase):
    def test_fixed_requests(self):
        cases = list(o.requests())
        self.assertEqual(len(cases), 8)
        self.assertEqual(cases[:3], [("via_api", {"ids": []}, []), ("via_api", {"ids": [2]}, [(2,"O'Brien")]),
                                     ("via_api", {"ids": [2,1]}, [(1,"日本語"),(2,"O'Brien")])])
        self.assertEqual(cases[3], ("via_sql", {"ids": []}, None))
        self.assertEqual(cases[-2:], [("rollback", {}, None), ("via_api", {"ids": [1,2]}, o.SEED)])

    def test_both_representations(self):
        good = [{"id":1,"label":"日本語"}]
        self.assertEqual(o.response(reply(good), [], "via_api", o.SEED[:1]), "PASS")
        for rows in ([], None, {"id":1}, [{"id":True,"label":"日本語"}], [{"id":1}],
                     [{"id":1,"label":"日本語","extra":1}], [{"id":1,"label":None}]):
            for mode in ("text", "structured", "both"):
                r = reply(rows)
                if mode == "text":
                    r["structuredContent"] = reply(good)["structuredContent"]
                if mode == "structured":
                    r["content"] = reply(good)["content"]
                with self.subTest(rows=rows,mode=mode), self.assertRaises(o.a.Failure):
                    o.response(r, [], "via_api", o.SEED[:1])

    def test_caught_needs_progress_and_error(self):
        log = [dict(msg="script_console", message=s) for s in o.CAUSE]
        err = o.t11.t05.ERROR
        self.assertEqual(o.response(err, log,"rollback",None), "期待失敗")
        for events in ([],log[1:],log[:-1],log[::-1],log+log[-1:]):
            with self.assertRaises(o.a.Failure):
                o.response(err,events,"rollback",None)
        for r in (dict(err, isError=1), dict(err,structuredContent={}), reply(None)):
            with self.assertRaises(o.a.Failure):
                o.response(r,log,"rollback",None)
        with self.assertRaises(o.a.Failure):
            o.response(err,log,"via_sql",None)

    def test_observed_full_values(self):
        with closing(sqlite3.connect(":memory:")) as conn:
            conn.execute("CREATE TABLE t12_rows(id,label)")
            conn.executemany("INSERT INTO t12_rows VALUES(?,?)",o.SEED)
            o.observe(conn)
            for sql in ("UPDATE t12_rows SET label='' WHERE id=2","INSERT INTO t12_rows VALUES(31,'fixed')",
                        "DELETE FROM t12_rows WHERE id=1"):
                conn.execute("SAVEPOINT fixture")
                conn.execute(sql)
                with self.assertRaises(o.a.Failure):
                    o.observe(conn)
                conn.execute("ROLLBACK TO fixture")
                conn.execute("RELEASE fixture")

    def test_secret_and_mode(self):
        with self.assertRaisesRegex(o.a.Failure, "^privacy$"):
            o.response(reply([{"label":o.MARKERS[0]}]), [], "via_api", [])
        with patch.object(o.sys,"argv",["offline.py","live"]), patch.object(o,"verify") as verify:
            with self.assertRaises(o.a.Failure):
                o.run()
            verify.assert_not_called()
