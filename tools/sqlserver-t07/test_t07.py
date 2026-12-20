"""実DB・資格情報を使わないT07の判定・異常停止の回帰試験。"""
import contextlib
import io
import json
import sqlite3
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import t07 as t


def reply(body):
    return {"content": [{"type": "text", "text": json.dumps(body)}], "structuredContent": body}


def completed(file):
    return {"level": "DEBUG", "msg": "sql_mutation_completed", "api": "pair",
            "file": str(Path(file + ".sql")), "rows_affected": 1}


def console(message):
    return {"level": "DEBUG", "msg": "script_console", "message": "t07-" + message}


class Checks(unittest.TestCase):
    def test_reject_target_or_shared_session_before_create(self):
        markers = []
        for fault in ("login", "version", "same-session", "list"):
            session, obs = Mock(), Mock()
            identity = dict(t.output.REFERENCE, session_id=18, db_name=t.b.DB, login_name=t.t03.LOGIN,
                            can_view_connections=0)
            if fault == "login":
                identity["login_name"] = "unexpected"
            if fault == "version":
                identity["product_version"] = "unexpected"
            names = ["transaction", "connection_info"]
            listing = [{"name": n, "inputSchema": {"type": "object"}} for n in names]
            session.request.side_effect = [
                {"protocolVersion": t.output.PROTOCOL, "serverInfo": {"name": "t07", "version": t.a.VERSION},
                 "capabilities": {"tools": {}}},
                {"tools": listing[:-1] if fault == "list" else listing},
                reply({"rows": [identity], "encryption": None})]
            session.logs.return_value = [{"msg": "starting", "go_version": "go1.27.4", "binary_version": t.a.VERSION},
                                         *[{"msg": msg} for msg in ("config_loaded", "api_config_loaded", "mcp_stdio_starting")]]
            report = {"observer_session": 18 if fault == "same-session" else 19}
            with self.subTest(fault=fault), self.assertRaises(t.a.Failure):
                t.drive(session, obs, True, names, Path("."), markers, report)
            obs.create.assert_not_called()
            obs.request.assert_not_called()

    def test_plan_and_fixtures(self):
        cases = list(t.plan())
        self.assertEqual(len(cases), 14)
        self.assertEqual([len(after) for _, _, _, after in cases],
                         [2, 2, 4, 4, 6, 6, 8, 10, 10, 12, 12, 14, 14, 16])
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            for live in (False, True):
                names = t.fixtures(work, "e" * 32, live)
                script = (work / "cases.js").read_text()
                expected = (t.HERE / "cases.js").read_text()
                if not live:
                    expected = expected.replace("const t07SQLiteTable = null;", 'const t07SQLiteTable = "' +
                                                t.table("e" * 32, False) + '";')
                self.assertEqual(script, expected)
                self.assertEqual(names, ["transaction", "connection_info"] if live else ["transaction"])
                for name in ("first.sql", "second.sql"):
                    self.assertEqual((work / name).read_text(), (t.HERE / "sql" / name).read_text().replace(
                        "[T07_TABLE]", "[" + t.table("e" * 32, live) + "]"))

    def test_state_must_include_all_and_only_committed_rows(self):
        before = {"b1a": "first-1", "b1b": "second-1"}
        good = [[k, v] for k, v in before.items()]
        for bad in (good[:1], good[::-1], good + [["b2a", "part"]], good + [["b2a", "part"], ["b2b", "extra"]],
                    good + [good[0]], [["b1a", "changed"], good[1]]):
            self.assertFalse(t.inspect_state(bad, before, before)["matches_after"])
        snap = t.inspect_state([["unknown-private", "private-value"]] * 17, {}, before)
        self.assertFalse(snap["exact"])
        self.assertIsNone(snap["keys"]["b1a"]["present"])
        self.assertNotIn("private", json.dumps(snap))

    def test_common_error_and_recovery(self):
        for route, case, _, _ in t.plan():
            body = {"first": 1, "second": 1} if route == "c" else {"success": True, "status": 200, "result": {}}
            good, bad = (t.t05.ERROR, reply(body)) if case["failure"] else (reply(body), t.t05.ERROR)
            t.check_reply(good, route, case, [])
            for wrong in (bad, dict(t.t05.ERROR, isError=1), dict(t.t05.ERROR, structuredContent={}),
                          reply({"attemptedSuccess": True}), dict(reply(body), content=[])):
                with self.assertRaises(t.a.Failure):
                    t.check_reply(wrong, route, case, [])

    def test_first_success_and_second_call_are_required(self):
        for route, case, _, _ in t.plan():
            if route == "b":
                events = [completed("first")]
                if not case["failure"]:
                    events.append(completed("second"))
            else:
                events = [console("first-one"), console("enter-second")]
            if case["failure"]:
                cause = "not-null" if case["failure"] == "not_null" else "primary-key"
                events.append(console(route + "-sqlserver-" + cause))
            if case["step"] == "caught":
                events.append(console("caught"))
            t.check_progress(events, Path("."), route, case, {}, "sqlserver")
            wrong_source = console("first-one") if route == "b" else completed("first")
            for bad in ([], events[1:], events[::-1], [wrong_source, *events[1:]], events + events, [completed("other")],
                        [dict(completed("first"), rows_affected=True)], [console("other")]):
                with self.assertRaises(t.a.Failure):
                    t.check_progress(bad, Path("."), route, case, {}, "sqlserver")
            if case["failure"]:
                for wrong in ("sqlite", "other-route"):
                    source = route + "-sqlite-" if wrong == "sqlite" else ("c" if route == "b" else "b") + "-sqlserver-"
                    swapped = [console(source + cause) if e.get("message") == "t07-" + route + "-sqlserver-" + cause else e
                               for e in events]
                    with self.assertRaises(t.a.Failure):
                        t.check_progress(swapped, Path("."), route, case, {}, "sqlserver")

    def test_early_stop_preserves_send_and_diagnosis(self):
        for problem in ("pre", "before-send", "partial-send", "lost-reply", "timeout", "observer", "no-first",
                        "double-exec", "partial-commit", "both-commit", "outside-changed", "failed-recovery"):
            with self.subTest(problem=problem):
                session, obs = Mock(), Mock()
                history = []
                committed = {}
                calls = list(t.plan())
                fail_index = 2 if problem == "failed-recovery" else 1
                def send(msg, markers, timeout):
                    route, case, before, after = calls[len(history)]
                    self.assertEqual(msg["params"]["arguments"], {"route": route, "step": case["step"]})
                    history.append(case["step"])
                    fail = len(history) - 1 == fail_index
                    row = session.mutation_row
                    if fail and problem == "before-send":
                        raise BrokenPipeError()
                    row["send_state"] = "不明" if fail and problem == "partial-send" else "送信済み"
                    if fail and problem in ("partial-send", "lost-reply"):
                        raise BrokenPipeError()
                    if fail and problem == "timeout":
                        raise TimeoutError()
                    committed.update(after)
                    logs = [completed("first")]
                    if not case["failure"]:
                        logs.append(completed("second"))
                    else:
                        cause = "not-null" if case["failure"] == "not_null" else "primary-key"
                        logs.append(console("b-sqlserver-" + cause))
                    if fail:
                        if problem == "no-first":
                            logs = []
                        elif problem == "double-exec":
                            logs *= 2
                        elif problem in ("partial-commit", "both-commit"):
                            committed["b2a"] = "first-2"
                            if problem == "both-commit":
                                committed["b2b"] = "second-2"
                        elif problem == "outside-changed":
                            committed["b1a"] = "changed"
                    session.logs.return_value = logs
                    return t.t05.ERROR if case["failure"] or (fail and problem == "failed-recovery") else reply(
                        {"success": True, "status": 200, "result": {}})
                def rows(_):
                    if (problem == "pre" and not history) or (problem == "observer" and len(history) == 2):
                        raise t.t05.observe.LostSync()
                    return [list(kv) for kv in sorted(committed.items())]
                session.request_limit.side_effect = send
                obs.rows.side_effect = rows
                report = {"runs": []}
                with contextlib.redirect_stdout(io.StringIO()), self.assertRaises(Exception):
                    t.sequence(session, obs, Path("."), [], report, "sqlserver")
                row = report["runs"][-1]
                reason = row["first_failure"]
                t.diagnose(obs, report)
                self.assertEqual(row["first_failure"], reason)
                self.assertEqual(history, [c["step"] for _, c, _, _ in calls[:0 if problem == "pre" else fail_index+1]])
                if problem in ("pre", "before-send"):
                    self.assertEqual(row["send_state"], "未送信")
                    self.assertNotIn("after_product_stop", row)
                elif problem in ("partial-commit", "both-commit", "outside-changed"):
                    self.assertFalse(row["post"]["matches_after"])
                else:
                    self.assertEqual(row["after_product_stop"]["observed"], problem != "observer")
                    self.assertEqual(row["send_state"], "不明" if problem == "partial-send" else "送信済み")

    def test_private_response_and_logs(self):
        marker = "t07-synthetic-private"
        with self.assertRaisesRegex(t.a.Failure, "privacy"):
            t.check_reply(reply({"first": marker}), "c", {"failure": None}, [marker])
        session = object.__new__(t.t05.Session)
        session.io = Mock()
        session.io.select.return_value = []
        session.errors = bytearray(json.dumps(console(marker)).encode() + b"\n")
        with self.assertRaisesRegex(t.a.Failure, "privacy"):
            session.logs([marker])

    def test_owner_mismatch(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "db"
            obs = t.Local(path, "1" * 32)
            obs.create("items")
            obs.owned["items"] += 1
            with self.assertRaises(t.t05.observe.OwnershipError):
                obs.rows("items")
            with self.assertRaises(ValueError):
                obs.close()
            with contextlib.closing(sqlite3.connect(path)) as independent:
                self.assertEqual(independent.execute("SELECT count(*) FROM sqlite_master WHERE type='table'").fetchone(), (1,))

    def test_report_cleanup_and_child_reaping(self):
        # 通信断または正常応答後の後始末失敗を保存結果まで検査する。
        for disconnect in (True, False):
            with tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                result = root / "record"
                result.mkdir()
                mkdir = tempfile.mkdtemp
                def make_dir(*args, **kw):
                    return str(result) if kw.get("prefix") == "t07-offline-" else mkdir(*args, **kw)
                def drive(session, obs, live, tools, work, markers, report):
                    if disconnect:
                        raise BrokenPipeError()
                def close(obs):
                    obs.conn.close()
                    raise ValueError("合成後始末失敗")
                with patch.object(t, "verify", return_value={}), patch.object(t, "drive", side_effect=drive), \
                     patch.object(t.platform, "system", return_value="Darwin"), patch.object(t.platform, "machine", return_value="arm64"), \
                     patch.object(t.a, "BINARY", "/bin/cat"), patch.object(t.tempfile, "mkdtemp", side_effect=make_dir), \
                     patch.object(t.Local, "close", autospec=True, side_effect=close), contextlib.redirect_stdout(io.StringIO()):
                    self.assertEqual(t.run("offline"), 1)
                record = json.loads((result / "result.json").read_bytes())
                self.assertEqual(record["cleanup"], "未確認")
                self.assertEqual(record["status"], "FAIL")
                self.assertEqual(record["reason"], "環境・通信・観測・後始末" if disconnect else "後始末未確認")
                self.assertTrue(record["fixtures_removed"] and record["reaped"])


if __name__ == "__main__":
    unittest.main()
