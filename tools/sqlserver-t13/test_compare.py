"""合成した業務応答・確定行・終了記録と実OSパイプでT13判定器を検査する。"""
import json
import selectors
import subprocess
import sys
import unittest
from pathlib import Path
from unittest import mock

import compare as c
from plan import Case, SEED, groups, rows


def success(value):
    body = {"value": value}
    return {"structuredContent": body, "content": [{"type": "text", "text": json.dumps(body)}]}


WORK = Path("/t13-fixture")


class Comparison(unittest.TestCase):
    def test_case_counts(self):
        for db in ("sqlite", "duckdb"):
            plan = dict(groups(db))
            all_cases = [x for sections in plan.values() for section in sections for x in section]
            self.assertEqual((len(plan), sum(map(len, plan.values())), len(all_cases)), (13, 23, 68))
            self.assertEqual(sum(bool(x.error) for x in all_cases), 9)

    def test_public_rows(self):
        for measured, want in [
            ([{"id": 2, "v": "異"}], [{"id": 2, "v": "正"}]),
            ([{"id": 3, "v": "正"}], [{"id": 2, "v": "正"}]),
            (rows(SEED)[::-1], rows(SEED)), (True, 1), ("1", 1), ("", None),
            ('{"x":1}', {"x": 1}), ("[1]", [1]), ("null", None),
            ({"rowsAffected": 0}, {"rowsAffected": 1})]:
            case = Case("A", "direct", "test", {}, want, SEED)
            with self.subTest(want=want):
                c.verdict(case, success(want), [], WORK)
                with self.assertRaisesRegex(c.a.Failure, "固定期待値"):
                    c.verdict(case, success(measured), [], WORK)
                other = success(want)
                other["structuredContent"] = {"value": measured}
                with self.assertRaisesRegex(c.a.Failure, "representations"):
                    c.verdict(case, other, [], WORK)

    def test_independent_storage(self):
        types, data = c.native("duckdb")
        for observed in (rows({1: "変更", 2: "山田"}), rows({**SEED, 31: "残存"})):
            line = "T13-OBS " + json.dumps(dict(items=observed, data=data, types=types))
            with mock.patch("compare.subprocess.run", return_value=subprocess.CompletedProcess([], 0, line.encode())):
                with self.assertRaisesRegex(c.a.Failure, "独立接続の確定行"):
                    c.observe("observer", Path("/fixture"), "duckdb", "read", SEED)

    def test_sql_progress(self):
        case = dict(groups("sqlite"))["multi-commit"][0][0]
        events = [dict(msg="sql_mutation_completed", level="DEBUG", api="pair",
                       file=str(WORK / (name + ".sql")), rows_affected=count)
                  for name, count in case.counts]
        c.verdict(case, success(case.want), events, WORK)
        for changed in (events[:1], events+events[1:], events[::-1]):
            with self.assertRaisesRegex(c.a.Failure, "SQL実行順・件数"):
                c.verdict(case, success(case.want), changed, WORK)

    def test_cause_and_recovery(self):
        failed, recovery = dict(groups("sqlite"))["js-rollback"][0]
        common = {"content": [{"type": "text", "text": "Tool execution failed"}], "isError": True}
        events = [dict(msg="script_console", message=s) for s in failed.markers]
        c.verdict(failed, common, events, WORK)
        for altered in (events[:1], events[::-1], events[:1]+[dict(msg="script_console", message="t13-duplicate-duckdb")]):
            with self.assertRaisesRegex(c.a.Failure, "先行実行・原因"):
                c.verdict(failed, common, altered, WORK)
        with self.assertRaises(c.a.Failure):
            c.verdict(recovery, common, [], WORK)
        c.verdict(recovery, success(recovery.want), [], WORK)

    def test_cleanup_and_original_failure(self):
        group = dict(initial=rows(SEED), sessions=[], removed=False)
        with self.assertRaisesRegex(c.a.Failure, "後始末未確認"):
            c.results(group, [])
        group["first_failure"] = "固定期待値"
        with self.assertRaisesRegex(c.a.Failure, "最初の失敗"):
            c.results(group, [])
        self.assertEqual(group["first_failure"], "固定期待値")

    def test_product_communication(self):
        # 子は実パイプから1要求を受けてから応答途中でEOF、または入力EOFまで待つ。
        for body, label in [("sys.stdout.write('{');sys.stdout.flush()", "応答欠落"),
                            ("sys.stdin.buffer.read()", "時間上限")]:
            with selectors.DefaultSelector() as selector, subprocess.Popen(
                    [sys.executable, "-c", "import sys;sys.stdin.buffer.readline();"+body],
                    stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE) as child:
                try:
                    io = c.Session(child, selector, [])
                    step = {"send_state": "未送信"}
                    io.mutation_row = step
                    with self.assertRaisesRegex(c.a.Failure, label):
                        io.request(c.a.INIT, [], 1)
                    self.assertEqual(step["send_state"], "送信済み")
                finally:
                    child.stdin.close()
                    child.wait(timeout=4)


if __name__ == "__main__":
    unittest.main()
