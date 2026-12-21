"""固定桁列、MCP両表現、JSの実行時型と、独立観測・停止境界の異常対照。"""
import copy
import json
import platform
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import t09
from fixtures import HERE, a
from observation import Remote


def reply(body, error=False):
    r = {"content": [{"type": "text", "text": json.dumps(body)}], "structuredContent": body}
    if error:
        r["isError"] = True
    return r


CASES = a.read_json((HERE / "cases.json").read_bytes())


class Precision(unittest.TestCase):
    def test_decimal_and_integer_mutations(self):
        for case, field, value in [
                (11, "id", "9223372036854775806"), (9, "id", "9007199254740992"),
                (8, "amount", "12345678901234567890.12345678901234567"),
                (9, "amount", "12345678901234567890.123456789012345670"),
                (0, "amount", "99999999999999999999.999999999999999999"),
                (6, "id", 1), (4, "amount", 0)]:
            c = CASES[case]
            row = {"case_key": 1, "id": c["stored_id"], "amount": c["stored_amount"]}
            body = {"js_strings": True, "rows": [row]}
            changed = copy.deepcopy(body)
            changed["rows"][0][field] = value
            for text, structured in [(body, changed), (changed, body), (changed, changed)]:
                with self.subTest(case=case, field=field), self.assertRaises(a.Failure):
                    frame = reply(text)
                    frame["structuredContent"] = structured
                    t09.check_reply(frame, "a", "read", c, 1, [])
            with self.assertRaises(a.Failure):
                t09.compare_rows(Mock(rows=lambda: [[1, changed["rows"][0]["id"], changed["rows"][0]["amount"]]]),
                                 [[1, row["id"], row["amount"]]], {})

    def test_wrong_row_partial_and_error(self):
        c = CASES[6]
        for body in [{"rows": [{"case_key": 1, "id": "0", "amount": CASES[4]["stored_amount"]}], "js_strings": True},
                     {"rows": [], "js_strings": True}, {"rows": [], "js_strings": False}]:
            with self.assertRaises(a.Failure):
                t09.check_reply(reply(body), "b", "read", c, 1, [])
        for route in ("a", "b"):
            for frame in (reply({"write": {"rowsAffected": 1}}),
                          {**t09.t05.ERROR, "structuredContent": {"partial": True}}, t09.t05.ERROR):
                with self.assertRaises(a.Failure):
                    t09.check_reply(frame, route, "save", CASES[12], 1, [])

    def test_js_types_before_serialization(self):
        script = (HERE / "route.js").read_text() + """
        let rows;
        const nyanCallMe = () => ({success:true,status:200,result:rows});
        const nyanRunSQL = () => rows;
        for (const route of ["a","b"]) {
          for (const [id,amount,ok] of [["1","1.200000000000000000",true],[1,"1.200000000000000000",false],["1",1,false]]) {
            rows = [{case_key:1,id,amount}];
            let pass = false;
            try { pass = preciseOperation(route,"read",{case_key:1}).js_strings; } catch (error) {}
            if (pass !== ok) process.exit(1);
          }
        }"""
        subprocess.run(["node", "-e", script], check=True, timeout=10)

    def test_observer_protocol_and_cleanup(self):
        for data in ({"ok": True, "rows": [], "spid": True}, {"ok": True, "spid": 4, "rows": [[1, 1, "1"]]},
                     {"ok": True, "spid": 7, "rows": []}, {"ok": True, "spid": 4, "rows": [None]}):
            remote = Remote.__new__(Remote)
            remote.sync, remote.rejected, remote.markers, remote.read_only = True, False, [], False
            remote.report = {"observer_session": 4, "observer_events": []}
            remote.child = Mock()
            remote.child.stdin.write.side_effect = len
            with patch("observation.read_reply", return_value=data), self.assertRaises(a.Failure):
                remote.request("rows")
            with self.assertRaises(a.Failure):
                remote.request("cleanup")
            self.assertEqual(remote.child.stdin.write.call_count, 1)
            self.assertFalse(remote.sync)
        for ok, absent, released, closed in [(False, False, True, True), (True, False, True, True),
                                             (True, True, False, True), (True, True, True, False)]:
            remote.report["object_id"] = 42
            with patch("observation.read_reply", return_value=dict(ok=ok, absent=absent, connection_released=released,
                       pool_closed=closed)), self.assertRaises(a.Failure):
                remote.receive("cleanup", 1)

    def test_git_preflight_fails_closed(self):
        commit = "1" * 40
        replies = ["feature/sqlserver\n", commit+"\n", "origin/feature/sqlserver\n", commit+"\n", ""]
        with patch("t09.subprocess.check_output", side_effect=replies):
            t09.git_check(commit)
        for i in range(5):
            for bad in ("mismatch", subprocess.CalledProcessError(1, "git")):
                with patch("t09.subprocess.check_output", side_effect=[*replies[:i], bad]) as call:
                    with self.assertRaises((a.Failure, subprocess.CalledProcessError)):
                        t09.git_check(commit)
                    self.assertEqual(call.call_count, i + 1)

    def test_live_files_and_schema(self):
        from fixtures import CHECK, EXAMPLE, fixtures, write_queries
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            token = "a" * 32
            fixtures(work, token, True)
            self.assertEqual((work / "precise_check.js").read_bytes(), CHECK.read_bytes())
            self.assertEqual((work / "example.sql").read_bytes(), EXAMPLE.read_bytes())
            write_queries(work, token, True, -51)
            for name in ("save", "read"):
                expected = (HERE / (name + ".sql")).read_text().replace("T09_TABLE", "##nyanql_t09_" + token).replace("T09_OWNER", "-51")
                self.assertEqual((work / (name + ".sql")).read_text(), expected)
            cfg = json.loads((work / "config.json").read_text())
            self.assertEqual(cfg["MaxOpenConnections"], 1)
            self.assertIs(cfg["DBTrustServerCertificate"], False)
        props = {"nyan_mode": {"type": "string", "enum": ["", "checkOnly"]},
                 "case_key": {"type": "integer"}, "id": {"type": "string"}, "amount": {"type": "string"}}
        one = {"name": "b_save", "inputSchema": {"type": "object", "properties": props}}
        t09.check_schema({"tools": [one]}, ["b_save"])
        for k in props:
            bad = copy.deepcopy(one)
            bad["inputSchema"]["properties"][k]["type"] = "number"
            with self.assertRaises(a.Failure):
                t09.check_schema({"tools": [bad]}, ["b_save"])

    @unittest.skipUnless(platform.system() == "Darwin" and platform.machine() == "arm64" and
                         (t09.b.ROOT / a.BINARY).is_file(), "固定Mac候補を用いる異常対照")
    def test_stop_after_write_and_cleanup_failure(self):
        class Changed(t09.Local):
            def rows(self):
                data = super().rows()
                if data:
                    data[0][1] = "0"
                return data

            def close(self):
                super().close()
                raise a.Failure("後始末の異常対照")

        with tempfile.TemporaryDirectory() as tmp, patch("t09.Local", Changed):
            target = Path(tmp) / "result.json"
            self.assertEqual(t09.execute(False, None, target), 1)
            r = json.loads(target.read_text())
            self.assertEqual([(row["tool"], row["status"]) for row in r["runs"]],
                             [("a_example", "PASS"), ("a_save", "FAIL")])
            self.assertEqual(r["runs"][-1]["send_state"], "送信済み")
            self.assertTrue(r["runs"][-1]["response_received"])
            self.assertEqual(r["reason"], "独立接続の保存値")
            self.assertEqual(r["diagnostic_count"], 1)
            self.assertFalse(r["diagnostic_matches_attempt"])
            self.assertTrue(r["reaped"] and r["fixtures_removed"])
            self.assertEqual((r["cleanup"], r["cleanup_failure"]), ("未確認", "後始末の異常対照"))

if __name__ == "__main__":
    unittest.main()
