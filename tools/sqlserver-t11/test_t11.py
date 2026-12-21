"""固定応答、上限の原因照合、失敗時停止と一度だけの実行条件の回帰。"""
import base64
import copy
import fcntl
import json
import platform
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import t11
from cases import VECTORS, cases, json_size


def success(case, route):
    body = {"success": True, "status": 200, "result": case.rows} if route == "a" else {"value": case.rows}
    return {"content": [{"type": "text", "text": json.dumps(body)}], "structuredContent": copy.deepcopy(body)}


class Checks(unittest.TestCase):
    def test_fixed_binary_guid_and_controls(self):
        for live in (False, True):
            suite = cases(live)
            self.assertEqual(len({c.id for c in suite}), 22)
            for case in suite:
                self.assertTrue(case.sql.startswith("SELECT "))
                self.assertNotRegex(case.sql.upper(), r"\b(?:INSERT|UPDATE|DELETE|CREATE|DROP|EXEC|INTO)\b")
                for route in ("a", "b"):
                    row = {}
                    t11.check_response(success(case, route), [], case, route, "", [], row)
                    self.assertEqual((row["observed_rows"], row["response_json_bytes"]),
                                     (len(case.rows), json_size(case.rows)))
        for v in VECTORS:
            if v["type"] == "UNIQUEIDENTIFIER" and v["value"]:
                self.assertRegex(v["value"], r"^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$")
            if v["id"].startswith("A") and v["value"] is not None:
                self.assertEqual(base64.b64decode(v["value"], validate=True), bytes.fromhex(v["stored"]))

    def test_live_typed_projection(self):
        for case in cases(True):
            if case.vector is None:
                continue
            v = case.vector
            guid = v["type"] == "UNIQUEIDENTIFIER"
            literal = "NULL" if v["input"] is None else ("'" + v["input"] + "'" if guid else "0x" + v["input"])
            self.assertIn(f"SELECT CAST({literal} AS {v['type']}) AS v", case.sql)
            self.assertTrue(case.sql.startswith("SELECT v, "))
            self.assertIn("CAST(DATALENGTH(v) AS int) AS n", case.sql)
            source = "CONVERT(binary(16), v)" if guid else "v"
            self.assertIn(f"CONVERT(varchar(max), {source}, 2) AS hx", case.sql)
            if guid:
                self.assertIn("LOWER(CONVERT(char(36), v)) AS ref", case.sql)

    def test_boundary_sizes_and_identity(self):
        suite = {c.id: c for c in cases(True)}
        self.assertEqual([json_size(suite[k].rows) for k in
                          ("D01","D02","D03","D04","D05","D06","D07")],
                         [1023,1024,1025,1020,1040,1024,1025])
        for case in suite.values():
            over_rows, over_bytes = len(case.rows) > 3, json_size(case.rows) > 1024
            self.assertFalse(over_rows and over_bytes)
            self.assertEqual(case.reject, "rows" if over_rows else "bytes" if over_bytes else "")
        sample = dict(db_name=t11.b.DB, login_name=t11.t05.t03.LOGIN, session_id=32767,
                      can_view_connections=1, **t11.t05.output.REFERENCE)
        for rows in ([sample], [{"session_id": 32767, "encrypt_option":"TRUE"}]):
            self.assertLessEqual(json_size(rows), 1024)
            self.assertLessEqual(len(rows), 3)

    def test_corrupted_encodings_in_either_representation(self):
        selected = {c.id:c for c in cases(True)}
        wrong = {
            "A01": ["AP-A", "AP+A=", "AP+A\n", "AP+B", None, [0,255,128]],
            "A02": ["AP8=", "AP8AAA", "AP8AAB=="], "A06":[None], "A07":[""],
            "A08": [{"a":1}], "B01": ["33221100-5544-7769-8899-aabbccddeeff",
                VECTORS[8]["input"], VECTORS[8]["value"][1:], VECTORS[8]["value"].replace("-","",1),
                "0011223-34455-6677-8899-aabbccddeeff",
                "MyIRAFVEd2aImaq7zN3u/w==",None], "B03":[None],"B04":[VECTORS[10]["value"]],
        }
        for key, changes in wrong.items():
            case = selected[key]
            for route in ("a", "b"):
                field = "result" if route == "a" else "value"
                for value in changes:
                    for mode in ("text","structured","both"):
                        reply = success(case, route)
                        altered = copy.deepcopy(reply["structuredContent"])
                        altered[field][0]["v"] = value
                        if mode != "structured":
                            reply["content"][0]["text"] = json.dumps(altered)
                        if mode != "text":
                            reply["structuredContent"] = altered
                        with self.assertRaises(t11.a.Failure):
                            t11.check_response(reply, [], case, route, "", [], {})

    def test_expected_rejection_needs_exact_error_and_cause(self):
        for case in (c for c in cases(True) if c.reject):
            for route in ("a", "b"):
                msg = f"t11-{route}-q_{case.id.lower()}-{case.reject}"
                event = dict(msg="script_console", message=msg)
                err = t11.t05.ERROR
                row = {}
                t11.check_response(err, [event], case, route, case.reject, [], row)
                self.assertTrue(row["cause_match"])
                for log in ([], [dict(event,message=msg+"x")], [event,event],
                            [dict(event,message=msg.replace(route+"-q","other-q"))]):
                    with self.assertRaises(t11.a.Failure):
                        t11.check_response(err, log, case, route, case.reject, [], {})
                for reply in (dict(err, isError=1), dict(err, structuredContent={}),
                              dict(err, content=err["content"]*2), success(case,route)):
                    with self.assertRaises(t11.a.Failure):
                        t11.check_response(reply, [event], case, route, case.reject, [], {})
                for value in (None, [], case.rows[:1]):
                    partial = copy.copy(case)
                    partial.rows = value
                    with self.assertRaises(t11.a.Failure):
                        t11.check_response(success(partial,route), [event], case, route, case.reject, [], {})
                with self.assertRaisesRegex(t11.a.Failure, "想定外のMCP"):
                    t11.check_response(err, [event], case, route, "", [], {})

    def test_secret_in_response(self):
        case = cases(True)[0]
        reply = success(case, "b")
        reply["content"][0]["text"] = '{"v":"T11-private-fixture"}'
        with self.assertRaisesRegex(t11.a.Failure, "privacy"):
            t11.check_response(reply, [], case, "b", "", ["T11-private-fixture"], {})

    def test_guard_and_exclusive_history(self):
        commit = "1"*40
        with tempfile.TemporaryDirectory() as tmp, patch.object(t11.platform, "system",return_value="Darwin"), \
                patch.object(t11.platform,"machine",return_value="arm64"), patch.object(t11.b,"ROOT",Path(tmp)), \
                patch.object(t11.t09,"git_check") as git, patch.object(t11,"live_environment") as env, \
                patch.object(t11,"execute") as execute:
            git.side_effect = t11.a.Failure("Git照合")
            with self.assertRaisesRegex(t11.a.Failure,"Git"):
                t11.run(["live",commit])
            git.side_effect = None
            with (Path(tmp)/".t11.lock").open("a") as lock:
                fcntl.flock(lock,fcntl.LOCK_EX)
                with self.assertRaisesRegex(t11.a.Failure,"排他"):
                    t11.run(["live",commit])
            (Path(tmp)/"t11-live-previous").mkdir()
            with self.assertRaisesRegex(t11.a.Failure,"既存"):
                t11.run(["live",commit])
            execute.assert_not_called()
            env.assert_not_called()

    @unittest.skipUnless(Path("/bin/zsh").is_file(), "Zshが必要")
    def test_launch_sequence(self):
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory)
            py = home / ".cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3"
            py.parent.mkdir(parents=True)
            py.write_text('#!/bin/sh\necho "$3" >> "$HOME/steps"\n[ "$3" != "$STOP" ]\n')
            py.chmod(0o700)
            uname = home / "uname"
            uname.write_text("#!/bin/sh\necho Darwin arm64\n")
            uname.chmod(0o700)
            trace = home / "steps"
            for shell in ("/bin/bash", "/bin/zsh"):
                for args, stop, commands, code in [
                    ([], "", [], 1), (["short"], "", [], 1), (["1"*40], "preflight", ["preflight"], 1),
                    (["1"*40], "live", ["preflight","live"], 1), (["1"*40], "", ["preflight","live"], 0),
                ]:
                    trace.unlink(missing_ok=True)
                    result = subprocess.run([shell, t11.HERE/"run_mac.sh", *args],
                        env={"PATH":directory+":/usr/bin:/bin", "HOME":directory, "STOP":stop},
                        capture_output=True, text=True, timeout=8)
                    self.assertEqual(result.returncode, code)
                    self.assertIn(f"T11_exit={code}",result.stdout)
                    self.assertEqual(trace.read_text().splitlines() if trace.exists() else [], commands)

    def test_environment_uses_exact_versions_and_listener(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(t11.t05,"CA",Path(tmp)/"synthetic"):
            t11.t05.CA.write_text("fixture")
            good = ["go version go1.27.4 darwin/arm64\n","github.com/microsoft/go-mssqldb v1.12.0\n",
                    "p7\ncssh\nn127.0.0.1:11433\n"]
            with patch.object(subprocess,"check_output",side_effect=good):
                t11.live_environment()
            for i, bad in [(0,""),(1,""),(2,"p7\ncssh-agent\nn127.0.0.1:11433\n"),
                           (2,"p7\ncssh\nn*:11433\n"),(2,subprocess.CalledProcessError(1, "lsof"))]:
                values = good.copy()
                values[i] = bad
                with patch.object(subprocess,"check_output",side_effect=values), self.assertRaises(t11.a.Failure):
                    t11.live_environment()


@unittest.skipUnless(platform.system()=="Darwin" and platform.machine()=="arm64" and
                     (t11.b.ROOT/t11.a.BINARY).is_file(), "Mac固定候補の異常対照")
class Candidate(unittest.TestCase):
    def test_unrelated_sql_failure_stops_before_recovery(self):
        fixtures = t11.fixtures
        def broken(work, live, suite):
            result = fixtures(work, live, suite)
            (work/"q_c03.sql").write_text("SELECT no_such_t11_column")
            return result
        with tempfile.TemporaryDirectory() as d, patch.object(t11, "fixtures", broken):
            dest = Path(d)/"result.json"
            self.assertEqual(t11.execute(False, None, dest, {}), 1)
            report = json.loads(dest.read_bytes())
        self.assertEqual(len(report["runs"]),1)
        self.assertEqual(report["runs"][0]["send_state"],"送信済み")
        self.assertTrue(report["runs"][0]["response_received"])
        self.assertEqual(report["reason"],"想定外のMCP共通エラー")
        self.assertTrue(report["profiles"][0]["reaped"] and report["fixtures_removed"])
        self.assertEqual(report["cleanup"],"確認済み")

    def test_wrong_limit_marker_and_secondary_cleanup_failure(self):
        fixtures = t11.fixtures
        def wrong(work,live,suite):
            result = fixtures(work,live,suite)
            script = work/"route_a.js"
            script.write_text(script.read_text().replace(' + "-rows"', ' + "-different"'))
            return result
        delete = t11.shutil.rmtree
        def delete_then_fail(path):
            delete(path)
            raise OSError("synthetic cleanup detail")
        with tempfile.TemporaryDirectory() as d:
            dest = Path(d)/"result.json"
            with patch.object(t11,"fixtures",wrong), patch.object(t11.shutil,"rmtree",delete_then_fail):
                self.assertEqual(t11.execute(False,None,dest,{}),1)
            report = json.loads(dest.read_bytes())
        self.assertEqual((report["runs"][-1]["case"],report["reason"]),("C03","上限拒否原因未確認"))
        self.assertEqual(report["runs"][-1]["first_failure"],report["reason"])
        self.assertTrue(all(p["reaped"] for p in report["profiles"]))
        self.assertEqual((report["cleanup_failure"],report["cleanup"]),("一時資材の削除","未確認"))
        self.assertNotIn("synthetic cleanup detail",json.dumps(report))


if __name__ == "__main__":
    unittest.main()
