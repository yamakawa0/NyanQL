"""固定期待値、両接続と異常時の制御を、実DB・実資格情報なしで検証する。"""
import contextlib
import io
import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import t06 as t

CASES = t.a.read_json((t.HERE / "expected.json").read_bytes())
STEPS = {c["step"]: c for c in CASES}


def reply(body):
    return {"structuredContent": body, "content": [{"type": "text", "text": json.dumps(body)}]}


def envelope(route, value):
    return reply({"success": True, "status": 200, "result": value} if route == "a" else {"value": value})


class Verdict(unittest.TestCase):
    def test_identity_and_order(self):
        values = [dict(id=n, **r) for n, r in zip((31, 8), STEPS["insert_two"]["rows"])]
        for route in ("a", "b"):
            def check(v):
                return t.check_response(envelope(route, v), route, STEPS["insert_two"], {}, [])
            self.assertEqual(check(values[::-1]), {"K2": 31, "K3": 8})
            for bad in ([], values[:1], values + values[:1], [values[0]] * 2,
                        [values[0], dict(values[1], id=31)], [values[0], dict(values[1], code="K1")],
                        [values[0], dict(values[1], label="取り違え")], [values[0], STEPS["insert_two"]["rows"][1]]):
                with self.assertRaises(t.a.Failure):
                    check(bad)
            for ident in (True, None, "8", 8.0, 0, -1, 2**31):
                with self.assertRaises(t.a.Failure):
                    check([values[0], dict(values[1], id=ident)])

    def test_old_new_and_direct_columns(self):
        for step, wrong in (("update", {"old_label": "更新", "new_label": "山田"}),
                            ("both", {"prior_label": "退避列"}), ("mixed", {"marker": True})):
            case = STEPS[step]
            for route in ("a", "b"):
                with self.assertRaises(t.a.Failure):
                    t.check_response(envelope(route, [dict(case["rows"][0], id=81, **wrong)]), route, case, {}, [])

    def test_zero_and_exec(self):
        for route, zero, mutation in (("a", [], {}), ("b", None, {"rowsAffected": 1})):
            for step in ("update_zero", "delete_zero"):
                t.check_response(envelope(route, zero), route, STEPS[step], {}, [])
                for wrong in (None if route == "a" else [], mutation):
                    with self.assertRaises(t.a.Failure):
                        t.check_response(envelope(route, wrong), route, STEPS[step], {}, [])
            for wrong in (zero, {"rowsAffected": True}, [], {"rowsAffected": 0}):
                with self.assertRaises(t.a.Failure):
                    t.check_response(envelope(route, wrong), route, STEPS["into_only"], {}, [])

    def test_representations_and_privacy(self):
        case = STEPS["insert_one"]
        good = dict(id=81, **case["rows"][0])
        msg = envelope("b", [good])
        msg["content"] = envelope("b", [dict(good, id=81.0)])["content"]
        with self.assertRaises(t.a.Failure):
            t.check_response(msg, "b", case, {}, [])
        record = {}
        msg = envelope("b", [dict(good, label="synthetic-private", **{"unknown-private": True})])
        with self.assertRaisesRegex(t.a.Failure, "privacy"):
            t.check_response(msg, "b", case, record, ["synthetic-private"])
        self.assertNotIn("private", json.dumps(record))
        self.assertTrue(record["unknown_columns"])

    def test_source_and_archive(self):
        known = {"K1": 20, "K2": 55, "K3": 91}
        for step, side, rows in (
            ("delete", "items", [[20, "K1", "更新"], [55, "K2", "O'Brien"], [91, "K3", "第三"]]),
            ("both", "audit", [[20, "K1", "更新"], [55, "K2", "併用後"]]),
            ("both", "audit", [[20, "K1", "更新"]] * 2),
            ("both", "audit", [[55, "K1", "更新"], [20, "K2", "O'Brien"]]),
            ("into_only", "audit", [[20, "K1", "更新"], [91, "K3", "第三"]]),
            ("into_only", "items", [[20, "K1", "退避後"], [55, "K2", "別の値"]]),
        ):
            self.assertFalse(t.snapshot(rows, STEPS[step][side], known, ())["matches"])
        snap = t.snapshot([[17, "想定外", "synthetic-private"]] * 5, {}, {}, ())
        self.assertFalse(snap["row_count_exact"])
        self.assertNotIn("synthetic", json.dumps(snap))

    def test_rollback_response(self):
        case = STEPS["duplicate"]
        t.check_response(t.t05.ERROR, "a", case, {}, [])
        for bad in (dict(t.t05.ERROR, structuredContent={"value": []}), envelope("a", [])):
            with self.assertRaises(t.a.Failure):
                t.check_response(bad, "a", case, {}, [])


class Control(unittest.TestCase):
    def test_no_create_on_invalid_list_or_identity(self):
        tool = {"name": "mutation", "inputSchema": {"type": "object"}}
        info = dict(tool, name="connection_info")
        init = {"protocolVersion": t.output.PROTOCOL, "serverInfo": {"name": "t06", "version": t.a.VERSION},
                "capabilities": {"tools": {}}}
        for listing in ([], [tool, tool], [dict(tool, inputSchema=False), info], [tool],
                        [dict(tool, outputSchema={}), info], [tool, info]):
            s, obs = Mock(), Mock()
            s.request.side_effect = [init, {"tools": listing}, reply({"rows": []})]
            s.logs.return_value = [{"msg": "starting", "go_version": "go1.27.4", "binary_version": t.a.VERSION},
                                   *[{"msg": m} for m in ("config_loaded", "api_config_loaded", "mcp_stdio_starting")]]
            with self.assertRaises(t.a.Failure):
                t.drive(s, obs, True, ["mutation", "connection_info"], CASES, Path("."), [], {"runs": []})
            obs.create.assert_not_called()
            obs.request.assert_not_called()
            s.request_limit.assert_not_called()

    def test_same_session_stops_before_ddl(self):
        session, obs = Mock(), Mock()
        listing = {"tools": [{"name": name, "inputSchema": {"type": "object"}} for name in ("mutation", "connection_info")]}
        data = dict(t.output.REFERENCE, db_name=t.b.DB, login_name=t.t03.LOGIN, session_id=65, can_view_connections=0)
        session.request.side_effect = [
            {"protocolVersion": t.output.PROTOCOL, "serverInfo": {"name": "t06", "version": t.a.VERSION},
             "capabilities": {"tools": {}}}, listing, reply({"rows": [data], "encryption": None})]
        session.logs.return_value = [{"msg": "starting", "go_version": "go1.27.4", "binary_version": t.a.VERSION},
                                     *[{"msg": m} for m in ("config_loaded", "api_config_loaded", "mcp_stdio_starting")]]
        with self.assertRaisesRegex(t.a.Failure, "独立セッション"):
            t.drive(session, obs, True, ["mutation", "connection_info"], CASES, Path("."), [], {"observer_session": 65})
        obs.request.assert_not_called()
        obs.create.assert_not_called()

    def test_live_sql_copies(self):
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            token = "ab" * 16
            t.fixtures(work, token, True)
            for path in (t.HERE / "sql").glob("*.sql"):
                sql = (work / path.name).read_text()
                for side in t.SIDES:
                    sql = sql.replace(t.local.name(token, side, True), "T06_" + side.upper())
                self.assertEqual(sql, path.read_text())
            cfg = json.loads((work / "config.json").read_text())
            self.assertIs(cfg["DBTrustServerCertificate"], False)
            self.assertNotIn("DBPassword", cfg)

    def test_failure_diagnostics_and_no_resend(self):
        case = STEPS["insert_one"]
        for problem in ("wrong-id", "disconnect", "lost-observer", "unknown-send", "not-sent"):
            with self.subTest(problem=problem):
                s, obs = Mock(), Mock()
                # 正常な送信前、書込み後の独立したIDは37。
                post = [[37, "K1", "山田"]]
                obs.rows.side_effect = [[], [], post, []] if problem != "lost-observer" else [
                    [], [], t.t05.observe.LostSync(), t.t05.observe.LostSync()]
                def send(*args):
                    if problem != "not-sent":
                        s.mutation_row["send_state"] = "不明" if problem == "unknown-send" else "送信済み"
                    if problem in ("disconnect", "unknown-send", "not-sent"):
                        raise BrokenPipeError()
                    ident = 40 if problem == "wrong-id" else 37
                    return envelope("a", [dict(id=ident, **case["rows"][0])])
                s.request_limit.side_effect = send
                s.logs.return_value = []
                report = {"runs": []}
                with contextlib.redirect_stdout(io.StringIO()), self.assertRaises(Exception):
                    t.sequence(s, obs, Path("."), [], [case], report)
                row, = report["runs"]
                reason = row["first_failure"]
                t.diagnose(obs, [case], report)
                self.assertEqual(row["first_failure"], reason)
                s.request_limit.assert_called_once()
                if problem == "not-sent":
                    self.assertEqual(row["post"], {})
                elif problem == "lost-observer":
                    self.assertTrue(all(not v["observed"] for v in row["post"].values()))
                else:
                    self.assertTrue(row["post"]["items"]["matches"])
                    self.assertEqual(row["post"]["items"]["keys"]["K1"]["id"], 37)
                    if problem == "wrong-id":
                        self.assertEqual(row["returned_ids"]["K1"], 40)

    def test_identity_reuse_across_routes(self):
        case = STEPS["insert_one"]
        obs = Mock()
        # 過去の経路で返却・保存されたIDを、次の経路で再び観測する。
        post = [[37, "K1", "山田"]]
        obs.rows.side_effect = [[], [], post, []] * 2
        report = {"runs": []}
        with patch.object(t, "exchange", return_value={"K1": 37}), contextlib.redirect_stdout(io.StringIO()):
            with self.assertRaisesRegex(t.a.Failure, "採番ID重複"):
                t.sequence(Mock(), obs, Path("."), [], [case], report)
        self.assertTrue(report["runs"][0]["new_ids_distinct"])
        self.assertFalse(report["runs"][1]["new_ids_distinct"])

    def test_cleanup_failure_blocks_completion(self):
        # 一時作表とDB読取りはSQLite。製品の代わりに待機する子を起動し、回収も検査する。
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            child = root / "wait"
            child.write_text("#!/bin/sh\nexec /bin/cat\n")
            child.chmod(0o700)
            result = root / "result"
            result.mkdir()
            original_mkdtemp = tempfile.mkdtemp

            def make_directory(*args, **kwargs):
                if kwargs.get("prefix") == "t06-offline-":
                    return str(result)
                return original_mkdtemp(*args, **kwargs)

            def fail_close(observer):
                observer.conn.close()
                raise ValueError("合成後始末失敗")

            with patch.object(t.tempfile, "mkdtemp", side_effect=make_directory), \
                    patch.object(t.platform, "system", return_value="Darwin"), \
                    patch.object(t.platform, "machine", return_value="arm64"), \
                    patch.object(t, "verify", return_value={}), patch.object(t.b, "ROOT", root), \
                    patch.object(t.a, "BINARY", "wait"), patch.object(t, "drive"), \
                    patch.object(t.local.Local, "close", autospec=True, side_effect=fail_close), \
                    contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(t.run("offline"), 1)
            record = json.loads((result / "result.json").read_text())
            self.assertEqual(record["cleanup"], "未確認")
            self.assertTrue(record["reaped"] and record["fixtures_removed"])
            self.assertNotEqual(record["status"], "completed")


if __name__ == "__main__":
    unittest.main()
