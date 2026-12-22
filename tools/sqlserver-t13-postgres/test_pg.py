"""PostgreSQL用の固定期待値・原因・接続先・SQL計測の異常対照。通信を開始しない。"""
import contextlib
import io
import json
import unittest
from pathlib import Path
from unittest import mock

import pg_offline as pg

a = pg.a
WORK = Path("/t13-offline")


def response(value):
    body = {"value": value}
    return {"structuredContent": body, "content": [{"type": "text", "text": json.dumps(body)}]}


class Postgres(unittest.TestCase):
    def test_fixed_plan(self):
        groups = list(pg.cases())
        sections = [s for _, batch in groups for s in batch]
        steps = [c for s in sections for c in s]
        self.assertEqual((len(groups), len(sections), len(steps)), (13, 23, 70))
        self.assertEqual({c.id[:3] for c in steps}, {"B%02d" % i for i in range(1, 9)})
        self.assertEqual(sum(bool(c.error) for c in steps), 9)
        for s in sections:
            for i, case in enumerate(s):
                if case.error:
                    self.assertIn("recover", s[i + 1].id)
                    self.assertFalse(s[i + 1].error)

    def test_target(self):
        product = dict(pg.IDENTITY)
        observer = dict(product, role="t13_observe", pid=42)
        pg.check_identity(product, observer, pg.IDENTITY)
        for key, wrong in (("db", "another"), ("role", "superuser"), ("cluster", "another"),
                           ("version", "140012"), ("local_socket", False), ("pid", True),
                           ("pid", 0), ("pid", "41")):
            for side in range(2):
                with self.subTest(key=key, side=side), self.assertRaises(a.a.Failure):
                    rows = [product.copy(), observer.copy()]
                    rows[side][key] = wrong
                    pg.check_identity(*rows, pg.IDENTITY)
        with self.assertRaisesRegex(a.a.Failure, "独立性"):
            pg.check_identity(product, dict(observer, pid=41), pg.IDENTITY)

    def test_identical_bad_public_results(self):
        case = dict(pg.cases())["read-direct"][0]
        selected = next(c for c in case if c.id == "B03-select")
        typed = next(c for c in case if c.op == "types")
        for c, alternatives in ((selected, [selected.want[::-1], selected.want[:1],
                    [dict(id=3, label="日本語"), selected.want[1]]]),
                (typed, [[dict(pg.TYPES, amount=1.25)], [dict(pg.TYPES, whole=str(pg.TYPES["whole"]))],
                         [dict(pg.TYPES, json_text={"k": 1})], [dict(pg.TYPES, missing="")]])):
            for value in alternatives:
                both = [response(value), response(value)]
                self.assertEqual(*both)
                for reply in both:
                    with self.assertRaises(a.a.Failure):
                        a.verdict(c, reply, [], WORK)
        good = response(typed.want)
        good["content"] = response(None)["content"]
        with self.assertRaises(a.a.Failure):
            a.verdict(typed, good, [], WORK)

    def test_sql_trace(self):
        c = dict(pg.cases())["multi-commit"][0][0]
        want = pg.expected_calls(c, pg.queries())
        pg.inspect_calls(want, want)
        for observed in (want[:1], want + want[:1], want[::-1],
                         [dict(want[0], Args=want[0]["Args"][::-1]), want[1]],
                         [dict(want[0], Types=["float64", "string"]), want[1]],
                         [dict(want[0], Method="Query"), want[1]],
                         [dict(want[0], SQL="SELECT $1"), want[1]]):
            with self.assertRaisesRegex(a.a.Failure, "SQLの方式"):
                pg.inspect_calls(observed, want)

    def test_rejection_and_state(self):
        c, recovery = dict(pg.cases())["multi-rollback"][0]
        common = {"content": [{"type": "text", "text": "Tool execution failed"}], "isError": True}
        events = [dict(api="pair", level="DEBUG", file=str(WORK / "insert_one.sql"),
                       rows_affected=1, msg="sql_mutation_completed"),
                  dict(msg="script_console", message="t13-duplicate-postgres")]
        a.verdict(c, common, events, WORK)
        for reply, ev in [(common, events[:1]), (common, events[::-1]),
                          (common, [events[0],dict(events[1], message="t13-row-limit")]),
                          (dict(common, structuredContent={"value": [1]}), events),
                          (response({"rowsAffected": 1}), events),
                          (common, [dict(events[0], api="other"), events[1]])]:
            with self.assertRaises(a.a.Failure):
                a.verdict(c, reply, ev, WORK)
        with self.assertRaises(a.a.Failure):
            a.verdict(recovery, common, [], WORK)
        with self.assertRaises(a.a.Failure):
            a.same(pg.plan.rows({**c.state, 31:"先行"}), pg.plan.rows(c.state), "確定行")
        with self.assertRaises(a.a.Failure) as caught:
            a.verdict(recovery, response("synthetic-private-marker"), [], WORK)
        self.assertNotIn("synthetic-private-marker", str(caught.exception))

    def test_first_failure(self):
        rmtree = pg.shutil.rmtree

        def cleanup_failure(work):
            rmtree(work)
            raise OSError("synthetic-private-marker")

        log = io.StringIO()
        with contextlib.redirect_stderr(log), mock.patch.object(pg.shutil, "rmtree", cleanup_failure):
            with self.assertRaisesRegex(a.a.Failure, "最初の原因"):
                with pg.group_workspace():
                    raise a.a.Failure("最初の原因")
        self.assertIn("後始末未確認", log.getvalue())
        self.assertNotIn("synthetic-private-marker", log.getvalue())
