"""合成入力・一時SQLite・子プロセスだけを使う判定器の回帰試験。"""

import contextlib
import io
import json
from pathlib import Path
import selectors
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch

import t05 as t


def tool(body):
    return {"structuredContent": body, "content": [{"type": "text", "text": json.dumps(body)}]}


class Checks(unittest.TestCase):
    def test_responses(self):
        envelope = {"success": True, "status": 200, "result": {}}
        t.response(tool(envelope), "a", 2)
        t.response(t.ERROR, "a", None)
        for n in (0, 1, 2):
            t.response(tool({"rowsAffected": n}), "b", n)
        for got, route, n in [
                (tool({"rowsAffected": 0}), "b", 1), (tool({"rowsAffected": False}), "b", 0),
                (tool({"rowsAffected": 1.0}), "b", 1), (tool({"rowsAffected": "2"}), "b", 2),
                (tool(envelope), "b", 1), (tool({"rowsAffected": 1}), "a", 1),
                (tool(envelope), "a", None), (t.ERROR, "b", 1),
                (dict(t.ERROR, structuredContent={}), "b", None),
                (dict(tool(envelope), structuredContent={"success": 1, "status": 200, "result": {}}), "a", 1)]:
            with self.subTest(route=route, n=n), self.assertRaises(t.a.Failure):
                t.response(got, route, n)

    def test_per_request_measurement(self):
        work = Path("/fixture")
        case = {"affected": 1, "op": "update"}
        log = {"msg": "sql_mutation_completed", "api": "a_update", "file": "/fixture/a_update.sql",
               "level": "DEBUG", "rows_affected": 1}
        self.assertEqual(t.step_logs([log], work, "a", case), 1)
        for logs in ([], [log, log], [dict(log, rows_affected=True)], [dict(log, rows_affected=2)],
                     [dict(log, file="/fixture/b_update.sql")]):
            with self.assertRaises(t.a.Failure):
                t.step_logs(logs, work, "a", case)

    def test_committed_values_and_order(self):
        expected = [[10, "更新"], [20, "O'Brien"]]
        for actual in ([[10, "旧値"], expected[1]], [expected[0], [20, "対象外行を変更"]],
                       expected[::-1], [*expected, [30, "部分挿入"]], [[10.0, "更新"], expected[1]]):
            with self.assertRaises(t.a.Failure):
                t.same(actual, expected, "確定行")

    def test_ownership(self):
        token = "a" * 32
        for args in ((token + ";", "a"), (token, "../b")):
            with self.assertRaises(ValueError):
                t.observe.table(*args, True)
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "fixture"
            obs = t.observe.Local(path, token)
            obs.create("a")
            name = t.observe.table(token, "a", False)
            obs.owned["a"] += 1
            with self.assertRaises(ValueError):
                obs.close()
            with contextlib.closing(t.observe.sqlite3.connect(path)) as conn:
                self.assertEqual(conn.execute("SELECT COUNT(*) FROM sqlite_master WHERE name=?", (name,)).fetchone(), (1,))

    def test_wire_failures(self):
        for script in ("import time; time.sleep(3)", "raise SystemExit(7)", "print('invalid-json', flush=True)",
                       "print('private-fixture', flush=True)"):
            with self.subTest(script=script), selectors.DefaultSelector() as io_select, subprocess.Popen(
                    [sys.executable, "-c", script], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE) as p:
                try:
                    session = t.Session(p, io_select)
                    with self.assertRaises((t.a.Failure, BrokenPipeError)):
                        session.request(t.a.INIT, ["private-fixture"], 0.2)
                finally:
                    if p.poll() is None:
                        p.kill()
                    p.wait()
                self.assertIsNotNone(p.returncode)

    def test_privacy_in_logs(self):
        # JSONのエスケープ後に復元される合成値も検出する。
        session = object.__new__(t.Session)
        session.io = Mock()
        session.io.select.return_value = []
        session.errors = bytearray(br'{"msg":"error","error_detail":"priva\u0074e-fixture"}' + b"\n")
        with self.assertRaisesRegex(t.a.Failure, "privacy"):
            session.logs(["private-fixture"])

    def test_identity_before_writes(self):
        s, obs = Mock(), Mock()
        s.request.side_effect = [
            {"protocolVersion": t.output.PROTOCOL, "serverInfo": {"name": "t05", "version": t.a.VERSION},
             "capabilities": {"tools": {}}},
            {"tools": [{"name": "mutation", "inputSchema": {"type": "object"}}, {"name": t.t03.IDENTITY, "inputSchema": {"type": "object"}}]},
            tool({"rows": [{"session_id": 41}]})]
        s.logs.return_value = [{"msg": "starting", "go_version": "go1.27.4", "binary_version": t.a.VERSION},
                               *({"msg": n} for n in ("config_loaded", "api_config_loaded", "mcp_stdio_starting"))]
        with patch.object(t.output, "identity"), self.assertRaisesRegex(t.a.Failure, "独立セッション"):
            t.drive(s, obs, True, ["mutation", t.t03.IDENTITY], [], Path("."), [], {"observer_session": 41})
        obs.create.assert_not_called()
        obs.request.assert_not_called()

    def test_recovery_failure_stops_sequence(self):
        cases = t.a.read_json((t.HERE / "expected.json").read_bytes())
        s, obs = Mock(), Mock()
        s.request.side_effect = [
            {"protocolVersion": t.output.PROTOCOL, "serverInfo": {"name": "t05", "version": t.a.VERSION},
             "capabilities": {"tools": {}}},
            {"tools": [{"name": "mutation", "inputSchema": {"type": "object"}}]},
        ]
        s.request_limit.side_effect = [*[tool({"success": True, "status": 200, "result": {}}) for _ in range(3)],
                                       t.ERROR, t.ERROR]
        start = [{"msg": "starting", "go_version": "go1.27.4", "binary_version": t.a.VERSION},
                 *({"msg": n} for n in ("config_loaded", "api_config_loaded", "mcp_stdio_starting"))]
        work = Path("/fixture")
        s.logs.side_effect = [start, *[[{"level": "DEBUG", "msg": "sql_mutation_completed",
                                         "file": str(work / ("a_" + c["op"] + ".sql")), "api": "a_" + c["op"],
                                         "rows_affected": c["affected"]}] for c in cases[:3]], []]
        obs.create.side_effect = [1, 2]
        snapshots = []
        before = []
        for c in cases[:4]:
            snapshots.extend([before, c["after"], []])
            before = c["after"]
        obs.rows.side_effect = [*snapshots, before]
        report = {"objects": {}, "runs": []}
        with self.assertRaises(t.a.Failure), contextlib.redirect_stdout(io.StringIO()):
            t.drive(s, obs, False, ["mutation"], cases, work, [], report)
        self.assertEqual([r["id"] for r in report["runs"]], ["a/" + c["step"] for c in cases[:5]])
        self.assertEqual(report["runs"][-1]["status"], "FAIL")
        self.assertEqual(s.request_limit.call_count, 5)

    def test_cleanup_failure_report(self):
        with tempfile.TemporaryDirectory() as tmp:
            bundle = Path(tmp)
            binary = bundle / t.a.BINARY
            binary.parent.mkdir(parents=True)
            binary.write_text("#!/bin/sh\nexit 0\n")
            binary.chmod(0o700)
            obs = Mock()
            obs.close.side_effect = ValueError("private-fixture")
            with patch.object(t, "verify", return_value={}), patch.object(t.b, "ROOT", bundle), \
                    patch.object(t.platform, "system", return_value="Darwin"), patch.object(t.platform, "machine", return_value="arm64"), \
                    patch.object(t.tempfile, "tempdir", tmp), patch.object(t.observe, "Local", return_value=obs), \
                    patch.object(t, "drive"), contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(t.run("offline"), 1)
            result = next(bundle.glob("t05-offline-*/result.json")).read_text()
            self.assertNotIn("private-fixture", result)
            report = json.loads(result)
            self.assertEqual((report["status"], report["cleanup"]), ("FAIL", "未確認"))
            self.assertTrue(report["reaped"] and report["fixtures_removed"])


if __name__ == "__main__":
    unittest.main()
