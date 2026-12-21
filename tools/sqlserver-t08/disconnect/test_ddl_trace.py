"""実際の親側の要求・応答と一時原本を使うDDL診断の対照。"""
import io
import json
import os
import sys
import tempfile
import unittest
from contextlib import redirect_stderr
from copy import deepcopy
from pathlib import Path
from unittest.mock import Mock, patch

from common import Failure
from t08c_live import Observer, save_result


def steps(names):
    result = []
    for name in names.split():
        if name.endswith("_state"):
            result.append({"stage": name.removesuffix("_state") + "_spid", "us": 3, "spid_match": True})
            result.append({"stage": name, "us": 3, "depth_match": True, "xact_state": "0"})
        else:
            result.append({"stage": name, "us": 3})
    return result


def fail_step(event, cause):
    event["cause"] = cause
    if cause == "spid_mismatch":
        event["spid_match"] = False
    elif cause == "depth_mismatch":
        event["depth_match"] = False
    elif cause == "state_mismatch":
        event["xact_state"] = "1"
    else:
        for field in ("spid_match", "depth_match", "xact_state"):
            event.pop(field, None)


def create(fail=None, rollback=None):
    trace = steps("precreate_state begin before_lookup absent create_table after_lookup id_valid seed commit commit_state register")
    if fail is None:
        return {"ok": True, "trace": trace, "object_id": 77}
    stage, cause = fail
    trace = trace[:1 + next(i for i, e in enumerate(trace) if e["stage"] == stage)]
    fail_step(trace[-1], cause)
    if stage not in ("precreate_spid", "precreate_state", "begin", "commit", "commit_spid", "commit_state"):
        trace.extend(steps("rollback rollback_state"))
        if rollback:
            where, cause = rollback
            trace = trace[:1 + next(i for i, e in enumerate(trace) if e["stage"] == where)]
            fail_step(trace[-1], cause)
    return {"ok": False, "trace": trace}


def cleanup(table, safe):
    events = steps("safe")
    if not safe:
        events[-1]["cause"] = "tx_unconfirmed"
    elif table == "owned":
        events += steps("begin lock owner_lookup owner drop commit commit_state final_lookup final_absent final_state")
        table = "dropped_absent"
    elif table == "creation_unconfirmed":
        events += steps("final_lookup final_absent final_state")
        table = "creation_absent"
    return {"ok": safe, "table": table, "tx_safe": safe, "connection_released": True,
            "pool_closed": True, "trace": events + steps("release pool")}


def observer():
    obs = Observer.__new__(Observer)
    obs.report = {"observer_events": []}
    obs.sync, obs.rejected, obs.read_only = True, False, False
    obs.child = Mock()
    obs.child.stdin.write.side_effect = len
    obs.markers = ["synthetic-private-marker"]
    return obs


def request(obs, cmd, payload):
    raw = payload if isinstance(payload, bytes) else json.dumps(payload).encode() + b"\n"
    # 作表・cleanupは別々の同期点で送受信する。大きい不正フレームも事前書込みで待たない。
    with tempfile.TemporaryFile() as reply:
        reply.write(raw)
        reply.seek(0)
        obs.child.stdout = reply
        return obs.request(cmd)


def check_go_frames():
    """Goの模擬ドライバから実際のプロトコルで生成した2応答を親の受信処理に通す。"""
    for pair in json.load(sys.stdin):
        obs = observer()
        for cmd, payload in zip(("create", "cleanup"), pair, strict=True):
            try:
                request(obs, cmd, payload)
            except Failure:
                assert payload["ok"] is False and obs.sync and obs.rejected
            else:
                assert payload["ok"] is True
            assert obs.report["observer_events"][-1]["response_valid"] is True


class DDLTests(unittest.TestCase):
    def test_create_failures_and_cleanup(self):
        for stage, cause, table in (
                ("precreate_spid", "no_rows", "not_created"), ("precreate_state", "state_mismatch", "not_created"),
                ("commit_spid", "spid_mismatch", "creation_unconfirmed"), ("begin", "bad_connection", "not_created"), ("before_lookup", "transport", "not_created"),
                ("absent", "already_exists", "not_created"), ("create_table", "canceled", "creation_unconfirmed"),
                ("after_lookup", "no_rows", "creation_unconfirmed"), ("id_valid", "invalid_id", "creation_unconfirmed"),
                ("seed", "deadline", "creation_unconfirmed"), ("commit", "mssql_unspecified", "creation_unconfirmed"),
                *(("commit_state", cause, "creation_unconfirmed") for cause in
                  ("unclassified", "scan", "depth_mismatch", "state_mismatch"))):
            for rollback in ([None] if stage in ("precreate_spid", "precreate_state", "begin", "commit", "commit_spid", "commit_state") else
                             [None, ("rollback", "tx_done"), ("rollback_spid", "spid_mismatch")]):
                with self.subTest(stage=stage, rollback=rollback):
                    obs = observer()
                    with self.assertRaisesRegex(Failure, stage + "・" + cause):
                        request(obs, "create", create((stage, cause), rollback))
                    self.assertTrue(obs.sync and obs.rejected)
                    with self.assertRaisesRegex(Failure, "停止後"):
                        obs.request("rows")
                    safe = stage not in ("precreate_spid", "precreate_state", "begin", "commit", "commit_spid", "commit_state") and rollback is None
                    report = cleanup(table, safe)
                    if safe:
                        request(obs, "cleanup", report)
                    else:
                        with self.assertRaisesRegex(Failure, "tx_unconfirmed"):
                            request(obs, "cleanup", report)
                    self.assertEqual(obs.report["observer_first_failure"]["stage"], stage)
                    self.assertEqual(obs.child.stdin.write.call_count, 2)
                    self.assertEqual(obs.report["observer_cleanup"]["table"], report["table"])

    def test_state_matches_are_checked_together(self):
        body = create(("commit_state", "depth_mismatch"))
        body["trace"][-1]["xact_state"] = "-1"
        obs = observer()
        with self.assertRaisesRegex(Failure, "commit_state・depth_mismatch"):
            request(obs, "create", body)
        self.assertIs(obs.report["observer_first_failure"]["depth_match"], False)
        self.assertEqual(obs.report["observer_first_failure"]["xact_state"], "-1")
        for key, value in (("depth_match", True), ("spid_match", False), ("xact_state", 0)):
            altered = deepcopy(body)
            altered["trace"][-1][key] = value
            with self.assertRaisesRegex(Failure, "診断形式"):
                request(observer(), "create", altered)

    def test_success_and_drop_traces(self):
        obs = observer()
        self.assertEqual(request(obs, "create", create())["object_id"], 77)
        result = request(obs, "cleanup", cleanup("owned", True))
        self.assertEqual(result["table"], "dropped_absent")
        self.assertNotIn("observer_first_failure", obs.report)
        for command, good in (("create", create()), ("cleanup", cleanup("owned", True))):
            for i in range(len(good["trace"])):
                for duplicate in (True, False):
                    changed = deepcopy(good)
                    changed["trace"][i:i+1] = [good["trace"][i]] * (2 if duplicate else 0)
                    obs = observer()
                    if command == "cleanup":
                        request(obs, "create", create())
                    with self.subTest(cmd=command, index=i), self.assertRaises(Failure):
                        request(obs, command, changed)
                    self.assertFalse(obs.sync)
                    self.assertNotIn("trace", obs.report["observer_events"][-1])

    def test_invalid_frames_and_no_retry(self):
        variants = [b'', b'{', b'{"ok":false,"ok":true}\n', b' '*8192+b'\n',
                    {"ok": False}, {"ok": True, "object_id": True, "trace": create()["trace"]}]
        for event in ({"stage": "unknown"}, {"us": -1}, {"us": True}, {"us": 2**54},
                      {"cause": False}, {"cause": "scan"}, {"extra": 1}, {"cause": "synthetic-private-marker"}):
            body = create()
            body["trace"][0].update(event)
            variants.append(body)
        for payload in variants:
            obs = observer()
            with self.assertRaises(Failure):
                request(obs, "create", payload)
            with self.assertRaisesRegex(Failure, "同期不明"):
                obs.request("cleanup")
            self.assertFalse(obs.sync)
            self.assertNotIn("synthetic-private-marker", json.dumps(obs.report))
            self.assertNotIn("observer_first_failure", obs.report)
            obs.child.stdin.write.assert_called_once()
        obs = observer()
        r, w = os.pipe()
        with os.fdopen(r, "rb") as empty, os.fdopen(w, "wb"):
            obs.child.stdout = empty
            obs.report["observer_events"].append({"command": "create"})
            with self.assertRaisesRegex(Failure, "期限超過"):
                obs.receive("create", 0)

    def test_representative_and_error_chain(self):
        body = create(("seed", "sql_server"))
        event = body["trace"][-4]
        rep = {"number": 3621, "state": 2, "class": 16}
        event.update(representative=rep, count=2, chain=[dict(rep, number=515), rep])
        obs = observer()
        with self.assertRaisesRegex(Failure, "seed・sql_server"):
            request(obs, "create", body)
        self.assertEqual(obs.report["observer_first_failure"]["representative"], rep)
        for bad in ({"count": True}, {"count": 3}, {"chain": [rep, dict(rep, number=515)]},
                    {"representative": dict(rep, state=256)}, {"message": "synthetic-private-marker"}):
            altered = deepcopy(body)
            altered["trace"][-4].update(bad)
            other = observer()
            with self.assertRaises(Failure):
                request(other, "create", altered)
            self.assertFalse(other.sync)
        for key, value in (("table", "dropped_absent"), ("ok", False), ("tx_safe", 0), ("pool_closed", False)):
            other = observer()
            with self.assertRaises(Failure):
                request(other, "create", body)
            with self.assertRaisesRegex(Failure, "診断形式"):
                request(other, "cleanup", dict(cleanup("creation_unconfirmed", True), **{key: value}))
            self.assertEqual(other.report["observer_first_failure"]["stage"], "seed")

    def test_controller_stops_at_create_and_saves_reason(self):
        from test_cut_review import diagnostic_run
        for last in ("cleanup_failed", "lost", "invalid"):
            failed = create(("seed", "unclassified"), ("rollback", "tx_done"))
            replies = [("identity", {"ok": True, "spid": 59, "match": True}),
                       ("authorize 70", {"ok": True}), ("create", failed)]
            if last == "cleanup_failed":
                replies.append(("cleanup", cleanup("creation_unconfirmed", False)))
            elif last == "invalid":
                replies.append(("cleanup", {"ok": False, "trace": []}))
            child = """import sys,json
print('{"ok":true,"ready":true}',flush=True)
for command,reply in json.loads(sys.argv[1]):
    if sys.stdin.readline().rstrip()!=command: sys.exit(4)
    print(json.dumps(reply),flush=True)
sys.exit(1)
"""
            def factory(_args, env, markers, report):
                return Observer([sys.executable, "-EsB", "-c", child, json.dumps(replies)], env, markers, report)
            code, report, _ = diagnostic_run(Failure("ケース到達"), observer_factory=factory)
            self.assertEqual((code, report["reason"], report["runs"]), (1, "観測器・create・seed・unclassified", []))
            self.assertEqual(report["observer_first_failure"]["stage"], "seed")
            self.assertEqual(report["diagnostic_skipped"], "所有ID未確認")
            self.assertEqual(report["privacy"], "未確認")
            self.assertEqual(report["cleanup"], "未確認")
            self.assertEqual(report["observer_exit"], 1)
            self.assertTrue(all(report[k] for k in ("forced", "reaped", "observer_reaped", "relay_closed", "fixtures_removed")))
            self.assertEqual([e["command"] for e in report["observer_events"]],
                             ["startup", "identity", "authorize", "create", "cleanup"])
            if last == "cleanup_failed":
                self.assertEqual(report["cleanup_failure"], "観測器・cleanup・safe・tx_unconfirmed")
            else:
                self.assertNotIn("observer_cleanup", report)
                self.assertFalse(report["observer_events"][-1].get("response_valid", False))

    def test_split_observation_protocol(self):
        from test_observation import GOOD, MODES
        for mode in MODES:
            for stage, cause, state_class in (
                    ("observe_spid", "scan", None), ("observe_spid", "spid_mismatch", None),
                    ("observe_state", "transport", None), ("observe_state", "depth_mismatch", "0"),
                    ("observe_state", "state_mismatch", "-1"), ("observe_state", "state_mismatch", "1"),
                    ("observe_state", "state_mismatch", "other"), ("read_rows", "no_rows", None)):
                obs = observer()
                request(obs, "create", create())
                trace = steps("observe_state read_rows")
                trace = trace[:1 + next(i for i, e in enumerate(trace) if e["stage"] == stage)]
                fail_step(trace[-1], cause)
                if state_class is not None:
                    trace[-1]["xact_state"] = state_class
                with self.assertRaisesRegex(Failure, f"{stage}・{cause}"):
                    request(obs, mode, {"ok": False, "trace": trace})
                self.assertTrue(obs.sync and obs.rejected)
                self.assertEqual(obs.report["observer_first_failure"], {"command": mode, **trace[-1]})
                if stage == "read_rows":
                    request(obs, "cleanup", cleanup("owned", True))
                else:
                    with self.assertRaisesRegex(Failure, "診断形式"):
                        request(obs, "cleanup", cleanup("owned", True))
                    self.assertFalse(obs.sync)
            spid, state = GOOD["trace"]
            malformed = [[], [state, spid], [spid], [state], [spid, spid, state], [spid, state, state],
                         [dict(spid, cause="spid_mismatch", spid_match=False), state],
                         [dict(spid, spid_match=1), state], [dict(spid, cause="scan"), state],
                         [dict(spid, spid_match=False), state], [spid, dict(state, depth_match=1)],
                         [spid, dict(state, xact_state=0)], [spid, dict(state, xact_state=True)],
                         [spid, dict(state, xact_state="unspecified")], [spid, dict(state, xact_state="-1")],
                         [spid, dict(state, cause="scan")], [spid, dict(state, extra=0)],
                         [spid, {"stage": "observe_state", "us": 3, "depth_match": True}]]
            for trace in malformed:
                with self.subTest(mode=mode, trace=trace):
                    obs = observer()
                    obs.report["observer_session"] = 59
                    with self.assertRaises(Failure):
                        request(obs, mode, dict(GOOD, trace=trace))
                    self.assertFalse(obs.sync)
                    self.assertNotIn("trace", obs.report["observer_events"][-1])
                    with self.assertRaisesRegex(Failure, "同期不明"):
                        obs.request("cleanup")
                    obs.child.stdin.write.assert_called_once()

    def test_save_failure_keeps_safe_reason(self):
        obs = observer()
        reason = "観測器・commit・mssql_unspecified"
        data = dict(reason=reason, extra=obs.markers[0])
        with tempfile.TemporaryDirectory() as tmp, redirect_stderr(io.StringIO()) as err:
            dest = Path(tmp)/"result.json"
            self.assertFalse(save_result(dest, data, obs.markers))
            self.assertEqual(json.loads(dest.read_bytes())["reason"], reason)
            with patch("t08c_live.b.save", side_effect=OSError(obs.markers[0])):
                self.assertFalse(save_result(dest, data, obs.markers))
            self.assertIn(reason, err.getvalue())
            self.assertNotIn(obs.markers[0], err.getvalue() + dest.read_text())


if __name__ == "__main__":
    unittest.main()
