"""観測応答を受けた親の判定と、停止後に子のパイプに届いた要求を照合する。"""
import json
import sys
import tempfile
import unittest
from pathlib import Path

from cases import snapshot
from t08c_live import Observer
from test_cut_review import diagnostic_run
from test_ddl_trace import cleanup, create, observer, request, steps

ROW = [1, 100, 7]
GOOD = {"ok": True, "spid": 59, "rows": [ROW], "trace": steps("observe_state")}
MODES = ("rows", "pending", "visible")
INVALID = {
    "文字列SPID": dict(GOOD, spid="59"),
    "別SPID": dict(GOOD, spid=60),
    "真偽SPID": dict(GOOD, spid=True),
    "真偽配列": dict(GOOD, rows=False),
    "真偽列": dict(GOOD, rows=[[True, 100, 7]]),
    "2列": dict(GOOD, rows=[[1, 100]]),
    "8行": dict(GOOD, rows=[ROW] * 8),
    "欠落": {"ok": True, "spid": 59, "trace": GOOD["trace"]},
}

# 後続の診断・後始末には正常応答を返せる状態を作る。受信コマンドだけを記録する。
PEER = """import json,sys
from pathlib import Path
replies, path = json.loads(sys.argv[1]), Path(sys.argv[2])
print('{"ok":true,"ready":true}', flush=True)
with path.open("w", buffering=1) as log:
    for line in sys.stdin:
        cmd = line.rstrip()
        print(cmd, file=log)
        if not replies or cmd != replies[0][0]:
            sys.exit(3)
        _, reply = replies.pop(0)
        print(json.dumps(reply), flush=True)
        if cmd == "cleanup":
            sys.exit(0)
sys.exit(1)
"""


def observe(mode):
    def drive(session, relay, obs, work, markers, report):
        snapshot(obs.rows(mode), [(100, 7)], [1])
        raise AssertionError("停止すべき応答を受理")
    return drive


def exercise(mode, body):
    replies = [("identity", {"ok": True, "spid": 59, "match": True}), ("authorize 70", {"ok": True}),
               ("create", create()), (mode, body), ("rows", GOOD), ("cleanup", cleanup("owned", True))]
    with tempfile.TemporaryDirectory() as tmp:
        log = Path(tmp) / "commands"
        def factory(_args, env, markers, report):
            args = [sys.executable, "-EsB", "-c", PEER, json.dumps(replies), str(log)]
            return Observer(args, env, markers, report)
        code, report, _ = diagnostic_run(None, observer_factory=factory, drive_case=observe(mode))
        commands = log.read_text().splitlines()
        assert commands[:4] == ["identity", "authorize 70", "create", mode]
        return code, report, commands[4:]


def run_go_peer(binary, counts_path, scenario):
    """Go試験から起動し、実際のserve＋模擬ドライバを親実行器の子として使う。"""
    def factory(_args, env, markers, report):
        args = [binary, "-test.run=^TestT08CParentBoundary$"]
        return Observer(args, dict(env, T08C_MOCK_COUNTS=counts_path, T08C_MOCK_SCENARIO=scenario), markers, report)

    if scenario == "normal":
        report = {"observer_events": []}
        obs = factory(None, {}, [], report)
        try:
            assert obs.request("startup")["ready"]
            report["observer_session"] = obs.request("identity")["spid"]
            obs.request("authorize 70")
            assert obs.request("create")["object_id"] == 77
            for mode in MODES:
                assert obs.rows(mode) == [ROW]
        finally:
            obs.close()
        assert report["observer_exit"] == 0 and report["observer_reaped"]
        assert report["observer_cleanup"]["table"] == "dropped_absent"
        return

    code, report, _ = diagnostic_run(None, observer_factory=factory, drive_case=observe("rows"))
    assert code == 1 and report["observer_exit"] == 1 and report["cleanup"] == "未確認"
    assert all(report[k] for k in ("observer_reaped", "reaped", "relay_closed", "fixtures_removed"))
    assert report["privacy"] == "未確認" and report["runs"] == []
    if scenario == "wire":
        assert report["reason"] == "観測接続の相違" and report["diagnostic_skipped"] == "観測器同期未確認"
    else:
        phase, cmd, skip, state = (("precreate_state", "create", "所有ID未確認", "1") if scenario == "precreate"
                                   else ("observe_state", "rows", "観測器拒否済み", "-1"))
        assert report["reason"] == f"観測器・{cmd}・{phase}・state_mismatch"
        assert report["observer_first_failure"]["xact_state"] == state
        assert report["diagnostic_skipped"] == skip and report["cleanup_failure"] == "観測器・cleanup・safe・tx_unconfirmed"
        assert report["observer_cleanup"]["tx_safe"] is False
        assert report["observer_events"][-1]["send_state"] == "送信済み"
        assert ("object_id" in report) == (scenario == "observe")


class ObservationTests(unittest.TestCase):
    def test_invalid_observation_stops_wire(self):
        for mode in MODES:
            for label, body in INVALID.items():
                with self.subTest(mode=mode, label=label):
                    code, report, extra = exercise(mode, body)
                    self.assertEqual((code, extra, report["runs"]), (1, [], []))
                    event = report["observer_events"][4]
                    self.assertEqual(event["command"], mode)
                    self.assertTrue(event["response_received"])
                    self.assertFalse(event["response_valid"])
                    self.assertFalse(event["ok"])
                    expected_reason = ("観測器固定項目" if label == "欠落" else
                                       "観測接続の相違" if "SPID" in label else "観測行の形式")
                    self.assertEqual(event["reason"], expected_reason)
                    self.assertEqual(report["reason"], event["reason"])
                    self.assertEqual(report["diagnostic_skipped"], "観測器同期未確認")
                    self.assertEqual(report["cleanup"], "未確認")
                    self.assertEqual(report["observer_events"][-1]["send_state"], "未送信")
                    self.assertNotIn("observer_cleanup", report)
                    self.assertEqual(report["observer_exit"], 1)
                    self.assertEqual(report["privacy"], "未確認")
                    self.assertTrue(all(report[k] for k in ("forced", "reaped", "relay_closed", "observer_reaped", "fixtures_removed")))
                    self.assertFalse(report["observer_forced"])

    def test_expected_rows_differ(self):
        for mode in MODES:
            for rows in ([], [[2, 100, 7]], [[1, 101, 7]], [[1, 100, 8]], [ROW, [2, 201, 11]]):
                with self.subTest(mode=mode, rows=rows):
                    code, report, extra = exercise(mode, dict(GOOD, rows=rows))
                    self.assertEqual((code, extra, report["runs"]), (1, ["rows", "cleanup"], []))
                    event = report["observer_events"][4]
                    self.assertTrue(event["response_valid"] and event["ok"])
                    self.assertIn(report["reason"], ("確定行数・重複または部分保存", "対象外行・物理ID", "行の型・キー・値"))
                    self.assertEqual(report["diagnostic"]["known_counts"]["100/7"], 1)
                    self.assertEqual(report["cleanup"], "確認済み")

    def test_valid_row_shapes(self):
        for mode in MODES:
            for size in (0, 1, 3, 7):
                rows = [[i + 1, 100 + i, 7] for i in range(size)]
                obs = observer()
                obs.report["observer_session"] = 59
                self.assertEqual(request(obs, mode, dict(GOOD, rows=rows))["rows"], rows)
                self.assertTrue(obs.sync and obs.report["observer_events"][-1]["ok"])

    def test_spid_limits(self):
        from common import Failure
        for mode in MODES:
            for spid in (0, 1, 32767, 32768):
                with self.subTest(mode=mode, spid=spid):
                    obs = observer()
                    obs.report["observer_session"] = spid
                    body = dict(GOOD, spid=spid)
                    if spid in (1, 32767):
                        self.assertEqual(request(obs, mode, body)["spid"], spid)
                    else:
                        with self.assertRaisesRegex(Failure, "観測接続の相違"):
                            request(obs, mode, body)
                        self.assertFalse(obs.sync)


if __name__ == "__main__":
    unittest.main()
