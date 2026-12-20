"""T05レビュー回帰。子は一時SQLiteに書込み、親は独立した接続と保存結果を検査する。"""

import contextlib
import io
import json
import shlex
import sqlite3
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import t05 as t

SECRET = "t05-private-synthetic"
CASES = json.loads((t.HERE / "expected.json").read_text())
STEPS = [r + "/" + c["step"] for r in ("a", "b") for c in CASES]


def peer(scenario, trace):
    def emit(event):
        print(json.dumps(event), file=sys.stderr, flush=True)

    for event in ("starting", "config_loaded", "api_config_loaded", "mcp_stdio_starting"):
        emit({"msg": event, "go_version": "go1.27.4", "binary_version": t.a.VERSION})
    fixtures = {c["step"]: c for c in CASES}
    with contextlib.closing(sqlite3.connect("offline.sqlite", isolation_level=None)) as db:
        for line in sys.stdin:
            msg = json.loads(line)
            method = msg["method"]
            if method == "initialize":
                result = {"protocolVersion": t.output.PROTOCOL, "serverInfo": {"name": "t05", "version": t.a.VERSION},
                          "capabilities": {"tools": {}}}
            elif method == "notifications/initialized":
                continue
            elif method == "tools/list":
                tool = {"name": "mutation", "inputSchema": {"type": "object"}}
                if scenario == "missing_schema":
                    del tool["inputSchema"]
                if scenario == "false_schema":
                    tool["inputSchema"] = False
                result = {"tools": [tool]}
            else:
                route, step = (msg["params"]["arguments"][key] for key in ("route", "step"))
                with trace.open("a") as out:
                    print(route + "/" + step, file=out)
                case = fixtures[step]
                op = case["op"]
                # 表名は本番と同じ形式で作成された試験表から得る。別引数は期待資材の合成値だけ。
                name, = db.execute("SELECT name FROM sqlite_master WHERE type='table' AND name LIKE ?",
                                   ("%_" + route,)).fetchone()
                sql = {"insert": f"INSERT INTO [{name}] VALUES (?,?),(?,?)",
                       "update": f"UPDATE [{name}] SET label=? WHERE id=?",
                       "delete": f"DELETE FROM [{name}] WHERE id=?"}[op]
                try:
                    n = 2 if scenario == "not_applied" and step == "insert" else db.execute(sql, case["args"]).rowcount
                except sqlite3.IntegrityError:
                    if scenario == "partial":
                        db.execute(f"INSERT INTO [{name}] VALUES (?,?)", (30, SECRET))
                    result = t.ERROR
                else:
                    if scenario == "other_row" and step == "update":
                        db.execute(f"UPDATE [{name}] SET label=? WHERE id=20", (SECRET,))
                    if scenario == "cross_table" and step == "insert":
                        other, = db.execute("SELECT name FROM sqlite_master WHERE type='table' AND name LIKE '%_b'").fetchone()
                        db.execute(f"INSERT INTO [{other}] VALUES (?,?)", (90, SECRET))
                    if scenario == "overflow" and step == "insert":
                        db.executemany(f"INSERT INTO [{name}] VALUES (?,?)", [(k, SECRET) for k in range(100, 104)])
                    if scenario == "disconnect" and step == "insert":
                        return
                    if (route, scenario) in (("a", "log_one"), ("b", "js_one")) and step == "insert":
                        n = 1
                    if route == "a":
                        api = "a_" + op
                        emit({"level": "DEBUG", "msg": "sql_mutation_completed", "api": api,
                              "file": str(Path(sys.argv[sys.argv.index("--api") + 1]).with_name(api + ".sql")), "rows_affected": n})
                        body = {"success": True, "status": 200, "result": {}}
                    else:
                        invalid_counts = {"bool": True, "float": 1.0, "string": SECRET}
                        body = {"rowsAffected": invalid_counts.get(scenario, n)}
                    result = {"content": [{"type": "text", "text": json.dumps(body)}], "structuredContent": body}
                    if scenario == "bad_text" and route == "b":
                        result["content"][0]["text"] = "unparseable"
                    if scenario == "private_reply":
                        result["extra"] = t.b.PASSWORD   # 既存の秘密情報検査マーカー
                    if scenario == "secret_reply":
                        result["extra"] = SECRET
            print(json.dumps({"jsonrpc": "2.0", "id": msg["id"], "result": result}), flush=True)
    emit({"msg": "mcp_stdio_stopped"})


def simulate(scenario, observer=t.observe.Local):
    """DB状態の対照値は、後始末直前に試験側が別途SELECTして採取する。"""
    with tempfile.TemporaryDirectory() as path, contextlib.ExitStack() as stack:
        root = Path(path)
        trace = root / "calls"
        trace.touch()
        binary = root / t.a.BINARY
        binary.parent.mkdir(parents=True)
        args = [sys.executable, "-E", "-s", "-B", str(Path(__file__).resolve()), "--peer", scenario, str(trace)]
        binary.write_text("#!/bin/sh\nexec " + shlex.join(args) + ' "$@"\n')
        binary.chmod(0o700)
        snapshots = {}

        class Witness(observer):
            def close(self):
                for route in self.owned:
                    name = t.observe.table(self.token, route, False)
                    snapshots[route] = list(self.conn.execute(f"SELECT id,label FROM [{name}] ORDER BY id"))
                super().close()

        for module, attr, replacement in ((t, "verify", lambda: {}), (t.b, "ROOT", root),
                                          (t.platform, "system", lambda: "Darwin"),
                                          (t.platform, "machine", lambda: "arm64"),
                                          (t.tempfile, "tempdir", path), (t.observe, "Local", Witness)):
            stack.enter_context(patch.object(module, attr, replacement))
        with contextlib.redirect_stdout(io.StringIO()):
            rc = t.run("offline")
        raw = next(root.glob("t05-offline-*/result.json")).read_text()
        if SECRET in raw:
            raise AssertionError("合成秘密情報の保存")
        return rc, json.loads(raw), trace.read_text().splitlines(), snapshots


class ReviewEvidence(unittest.TestCase):
    def stopped(self, scenario, step, why, observer=t.observe.Local, cleanup="確認済み"):
        rc, report, calls, states = simulate(scenario, observer)
        self.assertEqual((rc, report["status"], report["reason"], report["cleanup"]), (1, "FAIL", why, cleanup))
        self.assertTrue(report["reaped"] and report["fixtures_removed"])
        self.assertEqual(calls, STEPS[:STEPS.index(step) + 1])
        row = report["runs"][-1]
        self.assertEqual((row["id"], row["send_state"], row["first_failure"]), (step, "送信済み", why))
        self.assertEqual(row["write_outcome"], "不明・観測時点のみ")
        return row, states

    def test_wrong_counts_after_commit(self):
        for case, step, why, source in (
                ("log_one", "a/insert", "内部更新件数", "debug.rows_affected"),
                ("js_one", "b/insert", "更新応答", "MCP.structuredContent.rowsAffected")):
            with self.subTest(case=case):
                row, states = self.stopped(case, step, why)
                self.assertEqual(states[row["route"]], [(10, "山田"), (20, "O'Brien")])
                self.assertEqual((row["expected"], row["affected"], row["affected_source"]), (2, 1, source))
                target = row["post"]["target"]
                self.assertEqual((target["stage"], target["rows_read"], target["row_count_exact"]), ("製品回収後", 2, True))
                self.assertTrue(target["matches_after"] and not target["matches_before"])
                self.assertTrue(row["post"]["other"]["matches_after"])

    def test_acknowledged_without_rows(self):
        row, states = self.stopped("not_applied", "a/insert", "操作後の確定行")
        target = row["post"]["target"]
        self.assertEqual((row["affected"], states["a"], target["rows_read"]), (2, [], 0))
        self.assertTrue(target["matches_before"] and not target["matches_after"])

    def test_untouched_row(self):
        row, states = self.stopped("other_row", "a/update", "操作後の確定行")
        self.assertEqual(states["a"], [(10, "更新"), (20, SECRET)])
        target = row["post"]["target"]
        self.assertEqual((target["rows_read"], target["stage"], target["unexpected_rows"]), (2, "要求応答後", False))
        self.assertTrue(target["keys"]["10"]["value_matches_after"])
        self.assertEqual(target["keys"]["20"], {"present": True, "value_matches_before": False, "value_matches_after": False})

    def test_partial_constraint(self):
        row, states = self.stopped("partial", "a/duplicate", "操作後の確定行")
        self.assertEqual(states["a"][-1], (30, SECRET))
        target = row["post"]["target"]
        self.assertTrue(target["unexpected_rows"] and target["keys"]["30"]["present"])
        self.assertFalse(target["matches_before"] or target["matches_after"])
        self.assertNotIn("affected", row)

    def test_other_table_changed(self):
        row, states = self.stopped("cross_table", "a/insert", "他経路の確定行")
        self.assertTrue(row["post"]["target"]["matches_after"])
        self.assertTrue(row["post"]["other"]["unexpected_rows"])
        self.assertEqual(states["b"], [(90, SECRET)])

    def test_row_limit(self):
        row, states = self.stopped("overflow", "a/insert", "操作後の確定行")
        self.assertEqual(len(states["a"]), 6)
        target = row["post"]["target"]
        self.assertEqual((target["rows_read"], target["row_count_exact"], target["unexpected_rows"]), (4, False, True))
        self.assertIsNone(target["keys"]["90"]["present"])
        self.assertNotIn("committed_rows", row)

    def test_malformed_response_and_secret(self):
        for case, why in (("secret_reply", "tool content"), ("private_reply", "privacy")):
            with self.subTest(case=case):
                row, _ = self.stopped(case, "a/insert", why)
                self.assertEqual((row["affected"], row["affected_source"]), (2, "debug.rows_affected"))
                self.assertTrue(row["post"]["target"]["matches_after"])
        row, _ = self.stopped("bad_text", "b/insert", "invalid JSON")
        self.assertEqual((row["affected"], row["affected_source"]), (2, "MCP.structuredContent.rowsAffected"))

    def test_unusable_counts(self):
        for case in ("bool", "string", "float"):
            with self.subTest(case=case):
                row, _ = self.stopped(case, "b/insert", "更新応答")
                self.assertNotIn("affected", row)
                self.assertNotIn("affected_source", row)
                self.assertTrue(row["post"]["target"]["matches_after"])

    def test_disconnect_after_commit(self):
        row, states = self.stopped("disconnect", "a/insert", "応答欠落")
        self.assertFalse(row["response_received"])
        self.assertNotIn("affected", row)
        self.assertEqual(len(states["a"]), row["post"]["target"]["rows_read"])
        self.assertEqual(row["post"]["target"]["stage"], "製品回収後")

    def test_pre_send_failure(self):
        class Before(t.observe.Local):
            def rows(self, route):
                return [[10, SECRET]]
        rc, report, calls, _ = simulate("normal", Before)
        self.assertEqual((rc, calls, report["cleanup"]), (1, [], "確認済み"))
        row = report["runs"][-1]
        self.assertEqual((row["send_state"], row["post"], row["first_failure"]), ("未送信", {}, "操作前の確定行"))
        self.assertFalse(row["before_match"])

    def test_incomplete_send(self):
        s = object.__new__(t.Session)
        s.child = Mock()
        s.child.poll.return_value = None
        s.mutation_row = {"send_state": "未送信"}
        s.child.stdin.write.side_effect = BrokenPipeError
        with self.assertRaises(BrokenPipeError):
            s.send({"id": 4})
        self.assertEqual(s.mutation_row["send_state"], "不明")
        s.child.stdin.write.assert_called_once()
        s.child.stdin.flush.assert_not_called()

    def test_observation_and_cleanup_fail_separately(self):
        class WrongOwner(t.observe.Local):
            def rows(self, route):
                if route == "a" and getattr(self, "seen", False):
                    self.owned[route] += 1
                self.seen = True
                return super().rows(route)
        row, _ = self.stopped("log_one", "a/insert", "内部更新件数", WrongOwner, cleanup="未確認")
        entry = row["post"]["target"]
        self.assertEqual((entry["observed"], entry["stage"], entry["reason"]), (False, "製品回収後", "所有ID未確認"))
        self.assertIn("at", entry)
        self.assertTrue(row["post"]["other"]["observed"])
        self.assertEqual(row["affected"], 1)

    def test_unsynchronized_observer(self):
        obs = object.__new__(t.observe.Remote)
        obs.synchronized = False
        obs.child = Mock()
        row = {"id": "a/insert", "send_state": "不明", "first_failure": "時間上限", "post": {}}
        t.diagnose(obs, CASES, {"runs": [row]})
        for entry in row["post"].values():
            self.assertEqual(entry["reason"], "観測器同期不明")
        self.assertEqual(row["first_failure"], "時間上限")
        with self.assertRaises(t.observe.LostSync):
            obs.close()
        obs.child.stdin.write.assert_not_called()
        obs.child.stdin.close.assert_called_once()  # EOFで観測器自身の後始末を開始
        self.assertTrue(obs.child.wait.called)


class ToolSchemas(unittest.TestCase):
    def test_offline_peer(self):
        for case in ("missing_schema", "false_schema", "normal"):
            with self.subTest(case=case):
                rc, report, calls, _ = simulate(case)
                ok = case == "normal"
                self.assertEqual((rc, calls, bool(report.get("tools_list"))), (0 if ok else 1, STEPS if ok else [], ok))
                self.assertEqual(len(report["objects"]), 2 if ok else 0)
                self.assertTrue(report["reaped"] and report["fixtures_removed"])

    def test_schema_before_authorization(self):
        names = ["mutation", t.t03.IDENTITY]
        valid = [{"name": name, "inputSchema": {"type": "object"}} for name in names]
        t.check_tools({"tools": list(reversed(valid))}, names)
        invalid = [None, {}, "tools", [None, valid[1]], [dict(valid[0], name=False), valid[1]],
                   [valid[0]], [valid[0], valid[0]], [*valid, valid[0]], [valid[0], dict(valid[1], name="extra")]]
        for i, name in enumerate(names):
            invalid.append([{"name": name} if j == i else v for j, v in enumerate(valid)])
            for schema in (None, False, [], "object", {}, {"type": "array"}, {"type": False}):
                invalid.append([dict(v, inputSchema=schema) if j == i else v for j, v in enumerate(valid)])
        for number, tools in enumerate(invalid):
            with self.subTest(number=number):
                session, obs = Mock(), Mock()
                init = {"protocolVersion": t.output.PROTOCOL, "capabilities": {"tools": {}},
                        "serverInfo": {"version": t.a.VERSION, "name": "t05"}}
                session.request.side_effect = [init, {"tools": tools}]
                report = {"objects": {}, "runs": []}
                with self.assertRaises(t.a.Failure):
                    t.drive(session, obs, True, names, CASES, Path("."), [], report)
                self.assertFalse(report.get("tools_list", False))
                self.assertEqual(session.request.call_count, 2)
                session.request_limit.assert_not_called()
                obs.create.assert_not_called()
                obs.request.assert_not_called()


if __name__ == "__main__":
    if sys.argv[1:2] == ["--peer"]:
        peer(sys.argv[2], Path(sys.argv[3]))
    else:
        unittest.main()
