"""固定ケースと判定器の異常対照。試験用の合成値だけを使用する。"""
import collections
import dataclasses
import contextlib
import copy
import io
import json
import sqlite3
from pathlib import Path
import unittest
from unittest import mock

import compare_mysql as runner
from mysql_plan import expected_trace, groups, plan, queries, TYPES

a = runner.a
WORK = Path("/synthetic")
GROUPS = dict(groups())


def step(group, key):
    return next(c for section in GROUPS[group] for c in section if c.id == key)


def success(value):
    body = {"value": value}
    return {"structuredContent": body, "content": [{"type": "text", "text": json.dumps(body)}]}


def events(case):
    return [dict(msg="sql_mutation_completed", api=case.op, file=str(WORK/(name+".sql")),
                 level="DEBUG", rows_affected=n) for name, n in case.counts] + [
                     dict(msg="script_console", message=m) for m in case.markers]


class MySQL(unittest.TestCase):
    def test_plan_and_boundaries(self):
        sections = [section for batch in GROUPS.values() for section in batch]
        cases = [c for section in sections for c in section]
        self.assertEqual((len(GROUPS), len(sections), len(cases)), (13, 23, 76))
        self.assertEqual(collections.Counter(c.id[:3] for c in cases),
                         dict(C01=4, C02=22, C03=12, C04=16, C05=2, C06=10, C07=2, C08=8))
        self.assertEqual(sum(bool(c.error) for c in cases), 9)
        for section in sections:
            for i, c in enumerate(section):
                if c.error:
                    self.assertIn("recover", section[i+1].id)
                    self.assertFalse(section[i+1].error)
        for value, n in (([{"k":1}], 9), ([{"id":1}], 10), ([{"id":1}, {"id":2}], 19)):
            self.assertEqual(len(a.encoded(value).encode()), n)

    def test_generation_order_and_isolation(self):
        def snapshot(source):
            return [(name, [[dataclasses.asdict(c) for c in section] for section in batch])
                    for name, batch in source]
        sequential = snapshot(groups())
        for _ in range(2):
            self.assertEqual(snapshot(groups()), sequential)
            self.assertEqual(snapshot(list(groups())), sequential)
        gen = groups()
        name, first = next(gen)
        before = snapshot([(name, first)])
        remaining = dict(gen)
        self.assertEqual(snapshot([(name, first)]), before)
        for left, right in zip(first[0], remaining["read-direct"][0], strict=True):
            self.assertIsNot(left.args, right.args)
            if "ids" in left.args:
                self.assertIsNot(left.args["ids"], right.args["ids"])
            expected = copy.deepcopy(right.args)
            left.args["text"] = "合成変更"
            self.assertEqual(right.args, expected)

    def test_fixed_bind(self):
        text = "O'Brien・日本語 SELECT '猫' \"二重引用\""
        template = "SELECT CAST(/*text*/'x' AS CHAR) AS `first_value`, CAST(/*n*/0 AS SIGNED) AS n, CAST(/*text*/'x' AS CHAR) AS repeated"
        bound = "SELECT CAST(? AS CHAR) AS `first_value`, CAST(? AS SIGNED) AS n, CAST(? AS CHAR) AS repeated"
        self.assertEqual(queries()["bind"], template)
        self.assertEqual(queries()["scalar"].count(" AS value_text"), 1)
        for route, size, number_type in (("child", 236, "int64"), ("direct", 237, "float64")):
            case = step("read-"+route, "C02-bind")
            self.assertEqual(case.args, {"text":text, "n":37})
            request = a.b.request("tools/call", 5, name="entry", arguments=dict(op="bind", route=route, input=case.args))
            self.assertEqual(len(json.dumps(request).encode())+1, size)
            expected = dict(Method="Query", SQL=bound, Args=[text, 37, text], Types=["string", number_type, "string"])
            self.assertEqual(expected_trace(case, queries())["Calls"], [expected])
            row = dict(first_value=text, n=37, repeated=text)
            def response(row):
                return success(dict(success=True, status=200, result=[row]) if route=="child" else [row])
            a.verdict(case, response(row), [], WORK)
            for bad in (text.split(' "')[0], text+' "二重引用"', '別の値'):
                changed = dataclasses.replace(case, args=dict(text=bad, n=37))
                self.assertEqual(expected_trace(changed, queries())["Calls"], [expected])
                for key in ("first_value", "repeated"):
                    with self.subTest(route=route,key=key,bad=bad), self.assertRaises(a.a.Failure):
                        a.verdict(changed, response(dict(row, **{key:bad})), [], WORK)
            quoted = step("read-"+route, "C02-quoted")
            statement = "SELECT CAST(? AS SIGNED) AS `a``/*skip*/1`, 'it''s /*no*/1' AS quoted /* ordinary comment */ -- /*unused*/1"
            self.assertEqual(expected_trace(quoted,queries())["Calls"][0]["SQL"], statement)
            self.assertEqual(queries()["quoted"], statement.replace("?", "/*n*/0", 1))

    def test_sqlite_accepts_both_alias_spellings(self):
        case = step("read-child", "C02-bind")
        expected = expected_trace(case, queries())["Calls"][0]
        old = expected["SQL"].replace("`first_value`", "first_value")
        self.assertNotEqual(old, expected["SQL"])
        with contextlib.closing(sqlite3.connect(":memory:")) as db:
            for statement in (old, expected["SQL"]):
                result = db.execute(statement, expected["Args"])
                self.assertEqual([c[0] for c in result.description], ["first_value", "n", "repeated"])
                self.assertEqual(result.fetchall(), [tuple(expected["Args"])])
        with self.assertRaises(a.a.Failure):
            a.same(dict(expected, SQL=old), expected, "計測SQL全文")

    def test_calls_and_resources(self):
        c = step("multi-commit", "C06-multi-commit")
        want = expected_trace(c, queries())
        calls = want["Calls"]
        changed = [
            dict(want, Calls=calls[:1]), dict(want, Calls=calls+calls), dict(want, Calls=calls[::-1]),
            dict(want, Calls=[dict(calls[0], Method="Query"), calls[1]]),
            dict(want, Calls=[dict(calls[0], SQL=calls[0]["SQL"].replace("?", "$1", 1)), calls[1]]),
            dict(want, Calls=[dict(calls[0], Args=calls[0]["Args"][::-1]), calls[1]]),
            dict(want, Calls=[dict(calls[0], Args=[32, "先行"]), calls[1]]),
            dict(want, Calls=[dict(calls[0], Types=["string", "string"]), calls[1]]),
            dict(want, Events=want["Events"][:-1]), dict(want, Events=want["Events"]+["Begin"]),
            dict(want, InUse=1)]
        for actual in changed:
            with self.subTest(actual=actual), self.assertRaises(a.a.Failure):
                a.same(actual, want, "要求別SQL・引数・Tx・解放")
        typed = expected_trace(step("read-child", "C05-types"), queries())
        raw = typed["SourceTypes"].copy()
        raw[18] = "string"
        for actual in (dict(typed, SourceTypes=raw), dict(typed, Events=["Begin", "Query", "Commit"])):
            with self.assertRaises(a.a.Failure):
                a.same(actual, typed, "型・Rows解放")

    def test_zero_affected(self):
        for route in ("child", "direct"):
            same = step("crud-"+route, "C04-same")
            absent = step("crud-"+route, "C04-update-zero")
            self.assertEqual(same.state[same.args["id"]], same.args["label"])
            self.assertNotIn(absent.args["id"], absent.state)
            expected = expected_trace(same, queries())
            with self.assertRaises(a.a.Failure):
                a.same(expected_trace(absent, queries()), expected, "同値更新の取り違え")
            if route == "child":
                wrong = events(same)
                wrong[0]["rows_affected"] = 1
                with self.assertRaises(a.a.Failure):
                    a.verdict(same, success(same.want), wrong, WORK)
            else:
                with self.assertRaises(a.a.Failure):
                    a.verdict(same, success({"rowsAffected":1}), [], WORK)

    def test_both_versions_wrong(self):
        for key, wrong in (("amount", "1234567890123456.25"), ("doc", "[1]"), ("missing", ""),
                          ("empty_text", None), ("json_text", '{"k":1}'), ("bit_col", 1), ("flag", True),
                          ("raw_fixed", "A"), ("raw_var", ""), ("stamp", "2026-01-02T03:04:05Z")):
            reply = success([dict(TYPES, **{key:wrong})])
            for version_result in (reply, copy.deepcopy(reply)):
                with self.subTest(key=key), self.assertRaises(a.a.Failure):
                    a.verdict(step("read-direct", "C05-types"), version_result, [], WORK)
        mismatched = success([TYPES])
        mismatched["content"] = success(None)["content"]
        with self.assertRaises(a.a.Failure):
            a.verdict(step("read-direct", "C05-types"), mismatched, [], WORK)

    def test_transaction_and_recovery(self):
        reject = step("multi-rollback", "C06-multi-rollback")
        recover = step("multi-rollback", "C06-recover")
        reply = {"content":[{"type":"text", "text":"Tool execution failed"}], "isError":True}
        good = events(reject)
        a.verdict(reject, reply, good, WORK)
        for body, logs in ((dict(reply, structuredContent={"value":1}), good), (reply, good[:-1]),
                          (reply, good[::-1]), (reply, [good[0], dict(good[1], message="other-sql-error")])):
            with self.assertRaises(a.a.Failure):
                a.verdict(reject, body, logs, WORK)
        with self.assertRaises(a.a.Failure):
            a.verdict(recover, reply, [], WORK)
        for case, bad in ((reject, {**plan.SEED, 31:"先行"}),
                         (step("multi-commit", "C06-multi-commit"), {**plan.SEED, 32:"後続"})):
            with self.assertRaises(a.a.Failure):
                a.same(plan.rows(bad), plan.rows(case.state), "要求直後のSQLite確定行")

    def test_error_and_cleanup(self):
        real_remove = runner.shutil.rmtree
        def fail_after_remove(path):
            real_remove(path)
            raise OSError("合成例外")
        log = io.StringIO()
        with contextlib.redirect_stderr(log), mock.patch.object(runner.shutil, "rmtree", fail_after_remove):
            with self.assertRaisesRegex(a.a.Failure, "最初の失敗"):
                with runner.workspace():
                    raise a.a.Failure("最初の失敗")
            with self.assertRaisesRegex(a.a.Failure, "後始末未確認"):
                with runner.workspace():
                    pass
        self.assertIn("後始末未確認", log.getvalue())
        self.assertNotIn("合成例外", log.getvalue())


if __name__ == "__main__":
    unittest.main()
