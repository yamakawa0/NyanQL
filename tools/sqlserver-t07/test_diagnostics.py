"""観測器プロトコルの障害を独立したstdio子で再現する。接続先・実資格情報は使わない。"""
import contextlib
import io
import json
import os
from pathlib import Path
import sys
import tempfile
import time
import unittest
from unittest.mock import Mock, patch

SAMPLE = "t07-sensitive-synthetic"


def peer(scenario, history):
    diag_fd = os.environ.get("T07_DIAGNOSTIC_FD")
    counter = 0

    def emit(stage, state, cause=""):
        nonlocal counter
        counter += 1
        if diag_fd is not None:
            os.write(int(diag_fd), (json.dumps([stage, state, cause, counter]) + "\n").encode())

    def step(stage):
        emit(stage, "start")
        emit(stage, "ok")

    def reply(body):
        step("respond")
        print(json.dumps(body), flush=True)

    print(SAMPLE, file=sys.stderr)
    if scenario == "prestart":
        return 1
    emit("startup", "ok")
    for stage in ("validate", "config", "open"):
        step(stage)
    emit("connect", "start")
    if scenario == "preexit":
        emit("connect", "fail", "tcp_refused")
        return 1
    emit("connect", "ok")
    step("session_setup")
    for line in sys.stdin:
        verb = line.strip()
        with Path(history).open("a") as out:
            out.write(verb + "\n")
        if verb == "cleanup":
            ok = scenario not in ("reject_and_cleanup", "cleanup")
            emit("cleanup", "start")
            emit("cleanup", "ok" if ok else "fail", "" if ok else "cleanup_failed")
            reply({"ok": ok})
            step("conn_release")
            step("pool_release")
            return 0 if ok else 1
        if verb != "identity":
            return 2
        emit("identity_received", "ok")
        if scenario == "eof":
            return 1
        if scenario == "timeout":
            time.sleep(0.4)
            return 1
        if scenario == "bad_json":
            print(SAMPLE, flush=True)
            return 1
        if scenario == "missing_ok":
            print('{"ignored":true}', flush=True)
            continue
        if scenario == "extra":
            print(json.dumps({"ok": True, "session": 5, "reference_match": True, SAMPLE: SAMPLE}), flush=True)
            continue
        step("identity_sql")
        emit("identity_validate", "start")
        rejected = scenario in ("rejected", "reject_and_cleanup")
        emit("identity_validate", "fail" if rejected else "ok", "db_mismatch" if rejected else "")
        if scenario == "unsafe_trace":
            emit(SAMPLE, "fail", SAMPLE)
        if scenario == "missing_trace" and diag_fd is not None:
            os.ftruncate(int(diag_fd), 0)
        reply({"ok": False} if rejected else {"ok": True, "session": 5, "reference_match": scenario != "mismatch"})
    return 1


if __name__ == "__main__" and sys.argv[1:2] == ["peer"]:
    sys.exit(peer(*sys.argv[2:]))

import t07 as t
import remote_t07 as remote


def peer_command(scenario, history):
    return [sys.executable, "-E", "-s", "-B", str(Path(__file__).resolve()), "peer", scenario, str(history)]


class ObserverDiagnostics(unittest.TestCase):
    def check_with_peer(self, scenario):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            history = root / "history"
            children = []
            remote_class = remote.Remote

            def launch(command, env, report, *, read_only):
                self.assertTrue(read_only)
                self.assertEqual(command[-1], "check")
                child = remote_class(peer_command(scenario, history), env, report, read_only=read_only)
                children.append(child)
                if scenario in ("prestart", "preexit"):
                    child.child.wait(timeout=3)
                return child

            terminal = io.StringIO()
            with patch.object(t.b, "ROOT", root), patch.object(t, "verify", return_value={}), \
                 patch.object(t.platform, "system", return_value="Darwin"), patch.object(t.platform, "machine", return_value="arm64"), \
                 patch.object(t, "build_observer", return_value=__file__), patch.object(t.ssl, "SSLContext"), \
                 patch.object(t.b, "read_password", return_value=SAMPLE), patch.object(t.sys.stdin, "isatty", return_value=True), \
                 patch.object(terminal, "isatty", return_value=True), patch.object(remote, "Remote", side_effect=launch), \
                 patch.object(t, "run_product") as product, patch.object(t, "fixtures") as fixtures, \
                 contextlib.redirect_stdout(terminal), contextlib.redirect_stderr(terminal):
                rc = t.run("check")
            product.assert_not_called()
            fixtures.assert_not_called()
            self.assertEqual(len(children), 1)
            self.assertIsNotNone(children[0].child.returncode)
            path, = root.glob("t07-check-*/result.json")
            record = path.read_text()
            self.assertNotIn(SAMPLE, record + terminal.getvalue())
            d = json.loads(record)
            self.assertEqual((d["mode"], d["runs"], d["objects"]), ("check", [], {}))
            self.assertTrue(d["fixtures_removed"] and d["observer_reaped"])
            commands = history.read_text().splitlines() if history.exists() else []
            return rc, d, commands

    def test_readonly_results(self):
        for scenario, cause, commands in (
                ("normal", None, ["identity", "cleanup"]),
                ("prestart", "送信前に観測器終了", []), ("preexit", "送信前に観測器終了", []),
                ("eof", "応答EOF", ["identity"]), ("bad_json", "不正JSON", ["identity"]),
                ("extra", "応答構造不正", ["identity"]), ("missing_ok", "応答構造不正", ["identity"]),
                ("rejected", "観測器が明示的に拒否", ["identity", "cleanup"]),
                ("mismatch", "観測側照合不一致", ["identity", "cleanup"]),
                ("reject_and_cleanup", "観測器が明示的に拒否", ["identity", "cleanup"]),
                ("cleanup", "後始末未確認", ["identity", "cleanup"]),
                ("unsafe_trace", "観測器の診断記録不完全", ["identity", "cleanup"]),
                ("missing_trace", "観測器の診断記録不完全", ["identity", "cleanup"])):
            with self.subTest(scenario=scenario):
                rc, d, sent = self.check_with_peer(scenario)
                self.assertEqual(sent, commands)
                self.assertEqual(d.get("reason"), cause)
                self.assertEqual(rc, int(bool(cause)))
                if cause is None:
                    self.assertEqual((d["status"], d["cleanup"], d["observer_session"], d["observer_exit"]),
                                     ("completed", "確認済み", 5, 0))
                if scenario == "preexit":
                    self.assertEqual(d["observer_first_failure"], {"stage": "connect", "cause": "tcp_refused"})
                if scenario in ("prestart", "preexit", "eof", "bad_json"):
                    self.assertEqual((d["observer_exit"], d["cleanup"]), (1, "未確認"))
                if scenario == "reject_and_cleanup":
                    self.assertEqual(d["observer_first_failure"], {"stage": "identity_validate", "cause": "db_mismatch"})
                    self.assertEqual(d["observer_cleanup_io"]["cause"], "観測器が明示的に拒否")
                    self.assertEqual(d["cleanup"], "未確認")

    def test_old_and_new_transport(self):
        # 同じ子と要求で、受理済みT05 Remote（従来のT07）とT07専用実装を直接比較する。
        for scenario, old, new in (
                ("preexit", "環境・通信・観測・後始末", "送信前に観測器終了"),
                ("eof", "環境・通信・観測・後始末", "応答EOF"),
                ("bad_json", "環境・通信・観測・後始末", "不正JSON"),
                ("missing_ok", "観測器同期不明", "応答構造不正"),
                ("timeout", "時間上限", "応答期限超過"),
                ("rejected", "観測器が拒否・所有未確認", "観測器が明示的に拒否"),
                ("mismatch", "観測側照合", "観測側照合不一致"), ("normal", None, None)):
            for improved, expected in ((False, old), (True, new)):
                with self.subTest(scenario=scenario, improved=improved), tempfile.TemporaryDirectory() as tmp:
                    history = Path(tmp) / "commands"
                    command = peer_command(scenario, history)
                    obs = remote.Remote(command, {}, {}, read_only=True) if improved else t.t05.observe.Remote(command, {})
                    if scenario == "preexit":
                        obs.child.wait(timeout=3)
                    reason = None
                    try:
                        answer = obs.request("identity", timeout=0.2 if scenario == "timeout" else 3)
                        t.require(answer.get("reference_match") is True, "観測側照合不一致" if improved else "観測側照合")
                    except Exception as exc:
                        reason = t.t05.failure(exc)
                    finally:
                        try:
                            obs.close()
                            cleanup = "確認済み"
                        except Exception:
                            cleanup = "未確認"
                    self.assertEqual(reason, expected)
                    if scenario in ("preexit", "eof", "bad_json"):
                        self.assertEqual((obs.child.returncode, cleanup), (1, "未確認"))
                    self.assertIsNotNone(obs.child.returncode)
                    if history.exists():
                        self.assertLessEqual(history.read_text().splitlines().count("identity"), 1)

    def test_unreadable_ca_stops_before_prompt(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            with patch.object(t.b, "ROOT", root), patch.object(t, "verify", return_value={}), \
                 patch.object(t.platform, "system", return_value="Darwin"), patch.object(t.platform, "machine", return_value="arm64"), \
                 patch.object(t, "build_observer", return_value=__file__), patch.object(t, "CA", root / "absent"), \
                 patch.object(t.sys.stdin, "isatty", return_value=True), patch.object(t.sys.stderr, "isatty", return_value=True), \
                 patch.object(t.b, "read_password") as prompt, patch.object(remote, "Remote") as child, \
                 patch.object(t, "run_product") as product, contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(t.run("check"), 1)
            for unused in (prompt, child, product):
                unused.assert_not_called()
            path, = root.glob("t07-check-*/result.json")
            result = json.loads(path.read_bytes())
            self.assertEqual((result["phase"], result["reason"], result["cleanup"]),
                             ("専用CA読込み", "専用CA読込み失敗", "未開始"))

    def test_send_failure(self):
        obs = object.__new__(remote.Remote)
        obs.read_only, obs.synchronized, obs.report, obs.child = True, True, {}, Mock()
        for command in ("authorize 20", "create items", "rows items", "drop items", "identity extra"):
            with self.assertRaises(t.a.Failure):
                obs.request(command)
        obs.child.stdin.write.assert_not_called()
        obs.child.poll.return_value = None
        obs.child.stdin.write.side_effect = BrokenPipeError(SAMPLE)
        with self.assertRaisesRegex(t.a.Failure, "送信時パイプ切断"):
            obs.request("identity")
        self.assertEqual(obs.report["observer_first_io_failure"]["send_state"], "不明")
        obs.child.stdin.write.assert_called_once()

if __name__ == "__main__":
    unittest.main()
