"""通信断・独立観測・回復・後始末の異常対照。外部サービスを使用しない。"""
from copy import deepcopy
import json
import os
from pathlib import Path
import subprocess
import shutil
import tempfile
import time
import unittest
from unittest.mock import Mock, patch

from common import Failure, HERE, a, b, t05
from cases import check_cycle, check_target, snapshot
from relay import Relay
from t08c_live import Observer, cleanup_verified, diagnose, product


class DisconnectTests(unittest.TestCase):
    def test_three_live_originals_before_start(self):
        from common import verify_history
        import t08c_live as live
        from contextlib import ExitStack
        for fault in ("正常", "初回欠落", "再試験欠落", "初回変更", "再試験変更", "第3回欠落", "第3回変更", "追加の空ディレクトリ", "追加の原本", "原本リンク", "ハードリンク", "ディレクトリリンク", "ロック競合"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp, ExitStack() as stack:
                root = Path(tmp)
                expected = {}
                for label in ("初回", "再試験", "第3回"):
                    directory = root / ("t08-c-live-" + label)
                    directory.mkdir()
                    path = directory / "result.json"
                    path.write_bytes(label.encode())
                    expected[directory.name] = a.digest(path)
                    if fault == label + "欠落":
                        path.unlink()
                    if fault == label + "変更":
                        path.write_bytes(b"changed")
                    if fault == "原本リンク" and label == "初回":
                        path.rename(root / "fixture")
                        path.symlink_to(root / "fixture")
                if fault == "ディレクトリリンク":
                    directory.rename(root / "fixture")
                    directory.symlink_to(root / "fixture", target_is_directory=True)
                if fault == "ハードリンク":
                    os.link(path, root / "fixture")
                if fault == "ロック競合":
                    import fcntl
                    lock = stack.enter_context((root / ".t08.lock").open("a"))
                    fcntl.flock(lock, fcntl.LOCK_EX)
                if fault in ("追加の空ディレクトリ", "追加の原本"):
                    extra = root / "t08-c-live-extra"
                    extra.mkdir()
                    if fault == "追加の原本":
                        (extra / "result.json").write_text("{}")
                stack.enter_context(patch("common.LIVE_HISTORY", expected))
                if fault == "正常":
                    verify_history(root)
                stack.enter_context(patch.object(b, "ROOT", root))
                stack.enter_context(patch.object(live.platform, "system", return_value="Darwin"))
                stack.enter_context(patch.object(live.platform, "machine", return_value="arm64"))
                stack.enter_context(patch.object(live.os, "umask"))
                stack.enter_context(patch("builtins.print"))
                runner = stack.enter_context(patch.object(live, "_run_locked", return_value=0))
                if fault == "正常":
                    self.assertEqual(live.run("a" * 40), 0)
                    runner.assert_called_once_with("a" * 40)
                else:
                    self.assertEqual(live.run("a" * 40), 1)
                    runner.assert_not_called()

    def test_cut_and_recovery_order(self):
        for pending in (False, True):
            observed = "pending_observed" if pending else "commit_observed"
            events = [dict(generation=1, event=n) for n in
                      ("armed", "target_forwarded", observed, "next_request_held" if pending else "reply_held",
                       "precut_checked", "fault_cut", "error_received", "recovery_sent")]
            events.append(dict(generation=2, event="connected"))
            row = dict(generation=1, cut_generation=1,
                       cut_check=dict(stage="切断直前", ok=True, stdout_clear=True, product_running=True, peers_open=True),
                       send_state="送信済み", response_received=True,
                       error_match=True, recovery=dict(send_state="送信済み", response_received=True,
                                                       generation=2, health_match=True))
            check_cycle(row, events, pending)
            for i in range(len(events)):
                for changed in (events[:i] + events[i + 1:], events[:i] + events[i:i + 1] + events[i:]):
                    with self.subTest(pending=pending, index=i), self.assertRaises(Failure):
                        check_cycle(row, changed, pending)
            for k, v in (("cut_generation", 2), ("send_state", "不明"), ("send_state", "未送信"),
                        ("response_received", False), ("error_match", False)):
                with self.assertRaises(Failure):
                    check_cycle(dict(row, **{k: v}), events, pending)
            for k, v in (("generation", 1), ("send_state", "未送信"), ("response_received", False), ("health_match", False)):
                bad = deepcopy(row)
                bad["recovery"][k] = v
                with self.assertRaises(Failure):
                    check_cycle(bad, events, pending)
            wrong = deepcopy(events)
            wrong[5]["generation"] = 2
            with self.assertRaises(Failure):
                check_cycle(row, wrong, pending)
            with self.assertRaises(Failure):
                check_cycle(row, events[:2] + [events[-1]] + events[2:], pending)

    def test_snapshots(self):
        old = [[3, 100, 7]]
        rows = old + [[8, 501, 11], [12, 501, 22]]
        values = [(100, 7), (501, 11), (501, 22)]
        self.assertEqual(snapshot(rows, values, [3]), [3, 8, 12])
        for bad in (old, rows[:2], rows + [rows[1]], rows + [[19, 999, 7]], [[3, 100, 8]] + rows[1:],
                    [rows[0], rows[2], rows[1]], [[4, 100, 7]] + rows[1:], [[True, 100, 7]] + rows[1:]):
            with self.assertRaises(Failure):
                snapshot(bad, values, [3])
        with self.assertRaises(Failure):
            snapshot(old + [[4, 201, 11]], [(100, 7)], [3])
        summary = diagnose(rows + [[19, "合成秘密値", 8]])
        self.assertEqual(summary["other"], 1)
        self.assertNotIn("合成秘密値", json.dumps(summary, ensure_ascii=False))

    def test_first_failure_stops_control_loop(self):
        from cases import drive
        for fault in ("未送信", "異なる対象世代", "未切断", "先に成功応答", "確定未確認",
                      "二重確定", "回復失敗", "対象中に再接続"):
            with self.subTest(fault=fault):
                report = dict(observer_session=59, runs=[], relay_events=[])
                relay, session, obs = Mock(), Mock(), Mock()
                relay.generation, relay.sent_up, relay.permit = 1, True, False
                session.child.poll.return_value = None
                session.pending = bytearray()
                before = [[1, 100, 7]]
                committed = before + [[4, 501, 11], [5, 501, 22]]

                def read(mode):
                    if mode == "visible" and fault == "確定未確認":
                        return before
                    if mode == "rows" and not relay.sent_up:
                        return before
                    if relay.disconnect.called and fault == "二重確定":
                        return committed + [[6, 501, 22]]
                    return committed if session.send_tool.called else before

                obs.rows.side_effect = read
                def pump(_):
                    if fault == "未送信":
                        relay.sent_up = False
                    if fault == "異なる対象世代":
                        relay.generation = 2
                    if fault == "先に成功応答":
                        session.pending = b"{}"
                    if fault == "未切断" or session.pump.call_count > 1:
                        raise Failure("試験監視期限")
                    relay.arm.call_args.args[0]()

                session.send_tool.side_effect = lambda row, *_: row.update(send_state="送信済み")
                session.pump.side_effect = pump
                def received(*_):
                    if fault == "対象中に再接続":
                        relay.generation += 1
                    return t05.ERROR
                session.received.side_effect = received
                session.logs.return_value = [dict(level="DEBUG", msg="script_console", message=name)
                                             for name in ("t08c-tx-ok", "t08c-first-one", "t08c-second-one")]
                session.errors = b"".join(json.dumps(log).encode() + b"\n" for log in session.logs.return_value)
                def health(session, number, markers, observer, relay, row, reconnect=False):
                    row.update(session=70, generation=relay.generation, health_match=True)
                    if reconnect and fault == "回復失敗":
                        raise Failure("回復SQLの値・Tx")
                with patch("cases.health", side_effect=health), patch("cases.CASES", (
                        ("D05", 501, "multi_case"), ("D02-js", 202, "shared"))), self.assertRaises(Failure):
                    drive(session, relay, obs, HERE, [], report)
                self.assertEqual(len(report["runs"]), 1)
                session.send_tool.assert_called_once()
                self.assertEqual(report["runs"][0]["status"], "FAIL")
                if fault in ("未送信", "異なる対象世代", "未切断", "先に成功応答", "確定未確認"):
                    relay.disconnect.assert_not_called()
                else:
                    relay.disconnect.assert_called_once_with("fault_cut")

    def test_response_progress_privacy(self):
        marker = "synthetic-private-marker"
        progress = {"level": "DEBUG", "msg": "script_console", "message": "t08c-first-one"}
        tx = dict(progress, message="t08c-tx-ok")
        check_target(t05.ERROR, [tx, progress], "D02-js", HERE, [marker])
        for bad in ([dict(progress, message="sql-deadline")], [], [progress, progress]):
            with self.assertRaises(Failure):
                check_target(t05.ERROR, [tx, *bad], "D02-js", HERE, [marker])
        for reply in ({"content": [{"type": "text", "text": "[]"}]}, dict(t05.ERROR, isError=1),
                      dict(t05.ERROR, structuredContent={"partial": 1})):
            with self.assertRaises(Failure):
                check_target(reply, [progress], "D02-js", HERE, [marker])
        with self.assertRaisesRegex(Failure, "privacy"):
            check_target({"content": [{"type": "text", "text": marker}]}, [], "D05", HERE, [marker])

    def test_only_fixed_tunnel_owner(self):
        from relay import tunnel_owner
        good = b"p73\ncssh\nn127.0.0.1:11433\n"
        with patch("relay.subprocess.run", return_value=Mock(returncode=0, stdout=good)):
            self.assertEqual(tunnel_owner(), 73)
        for data, code in ((good, 1), (good + good, 0), (good.replace(b"cssh", b"cother"), 0),
                          (good.replace(b"127.0.0.1", b"*"), 0)):
            with patch("relay.subprocess.run", return_value=Mock(returncode=code, stdout=data)), self.assertRaises(Failure):
                tunnel_owner()
        relay = Relay.__new__(Relay)
        relay.tunnel_pid = 73
        with patch("relay.tunnel_owner", return_value=74), patch("relay.socket.create_connection") as dial:
            with self.assertRaises(Failure):
                relay.dial()
            dial.assert_not_called()

    def test_relay_denies_before_dial(self):
        for permit, owned, occupied in ((False, True, False), (True, False, False), (True, True, True)):
            relay = Relay.__new__(Relay)
            client = Mock()
            relay.listener = Mock()
            relay.listener.accept.return_value = client, ("127.0.0.1", 34567)
            relay.pid, relay.port, relay.permit = 77, 45678, permit
            relay.front = Mock() if occupied else None
            relay.dial = Mock()
            with patch("relay.product_socket", return_value=owned), self.assertRaises(Failure):
                relay.accept()
            client.close.assert_called_once()
            relay.dial.assert_not_called()

    def test_recovery_requires_old_closed_and_empty_queue(self):
        relay = Relay.__new__(Relay)
        relay.listener, relay.permit, relay.front = Mock(), False, Mock()
        send = Mock()
        with self.assertRaises(Failure):
            relay.recovery(send)
        relay.front = None
        with patch("relay.select.select", return_value=([relay.listener], [], [])), self.assertRaises(Failure):
            relay.recovery(send)
        send.assert_not_called()

    def test_observer_loss(self):
        obs = Observer.__new__(Observer)
        obs.report = {"observer_events": [], "observer_session": 59}
        obs.sync, obs.rejected, obs.read_only = False, False, False
        obs.child = Mock()
        with self.assertRaisesRegex(Failure, "同期不明"):
            obs.rows("rows")
        obs.child.stdin.write.assert_not_called()
        obs.sync, obs.markers = True, []
        obs.child.stdin.write.side_effect = len
        from test_ddl_trace import steps
        body = {"ok": True, "spid": 70, "rows": [], "trace": steps("observe_state")}
        with patch("t08c_live.read_reply", return_value=body), self.assertRaisesRegex(Failure, "観測接続"):
            obs.rows("rows")
        self.assertFalse(obs.sync)

    def test_cleanup_is_independent(self):
        record = dict(reason="試験監視期限", observer_events=[{"command": "create", "ok": True}],
                      observer_reaped=True, observer_exit=0, observer_forced=False, relay_closed=True,
                      pid=17, reaped=True, relay_release=dict(front=True, back=True, listener=True), observer_cleanup=dict(tx_safe=True, connection_released=True,
                                                             pool_closed=True, table="dropped_absent"))
        cleanup_verified(record)
        for k, v in (("table", "drop_committed"), ("tx_safe", False), ("connection_released", False), ("pool_closed", False)):
            bad = deepcopy(record)
            bad["observer_cleanup"][k] = v
            with self.assertRaises(Failure):
                cleanup_verified(bad)
            self.assertEqual(bad["reason"], "試験監視期限")
        for k, v in (("relay_closed", False), ("reaped", False), ("observer_forced", True), ("observer_exit", False),
                    ("observer_exit", 1), ("observer_reaped", False)):
            with self.assertRaises(Failure):
                cleanup_verified(dict(record, **{k: v}))

    def test_send_unknown_never_retried(self):
        from cases import Session
        session = Session.__new__(Session)
        session.child = Mock()
        session.child.poll.return_value = None
        session.child.stdin.write.side_effect = BrokenPipeError
        row = dict(id=5, send_state="未送信", response_received=False)
        with self.assertRaises(BrokenPipeError):
            session.send_tool(row, "multi_case", {"logical_id": 201})
        self.assertEqual(row["send_state"], "不明")
        session.child.stdin.write.assert_called_once()
        self.assertFalse(row["response_received"])

    def test_interrupt_reaps_child_and_inspects_logs(self):
        # 模擬子の記号だけを出力。汎用コマンドや接続先を受け付けない。
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            exe = root / "fixture"
            exe.write_text('#!/bin/sh\necho synthetic-private-marker >&2\nexec /bin/cat\n')
            exe.chmod(0o700)
            report = {}
            def stop(session):
                session.pump(time.monotonic() + 2)
                raise KeyboardInterrupt
            relay = Mock()
            relay.readers.return_value = []
            with patch.object(b, "ROOT", root), patch.object(a, "BINARY", "fixture"), self.assertRaises(KeyboardInterrupt):
                product(root, {}, relay, report, ["synthetic-private-marker"], stop)
            self.assertTrue(report["forced"] and report["reaped"])
            self.assertEqual(report["reason"], "中断")
            self.assertEqual(report["privacy"], "FAIL")
            self.assertNotIn("synthetic-private-marker", json.dumps(report))

    def test_git_failures_stop_before_verification(self):
        with tempfile.TemporaryDirectory() as tmp:
            git = Path(tmp) / "git"
            git.write_text('''#!/bin/sh
case "$*" in
  "rev-parse --abbrev-ref HEAD") value=feature/sqlserver; n=1;;
  "rev-parse HEAD") value=$FIXTURE_COMMIT; n=2;;
  "rev-parse --abbrev-ref --symbolic-full-name @{u}") value=origin/feature/sqlserver; n=3;;
  "rev-parse @{u}") value=$FIXTURE_COMMIT; n=4;;
  "status --porcelain") value=""; n=5;;
  *) exit 9;;
esac
printf '%s\\n' "$value"
test "$n" != "$FAIL_STAGE"
''')
            git.chmod(0o700)
            commit = "c" * 40
            for shell in filter(None, (shutil.which("bash"), shutil.which("zsh"))):
                for stage in range(1, 6):
                    p = subprocess.run([shell, HERE / "run_mac.sh", commit], text=True, capture_output=True,
                                     env={"PATH": tmp + ":/usr/bin:/bin", "FIXTURE_COMMIT": commit, "FAIL_STAGE": str(stage)}, timeout=3)
                    self.assertEqual(p.returncode, 1)
                    self.assertIn("取得できませんでした", p.stderr)
                    self.assertNotIn("2. macOS", p.stdout)


if __name__ == "__main__":
    unittest.main()
