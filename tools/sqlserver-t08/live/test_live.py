"""ネットワークなし。A→Bの進行、原因、監視期限と後始末の失敗記録を確認する。"""
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import run_live as runner
import suite as s


def result(body):
    return {"content": [{"type": "text", "text": json.dumps(body)}], "structuredContent": body}


def console(label):
    return {"level": "DEBUG", "msg": "script_console", "message": label}


class Peer:
    def __init__(self, fault="", work=Path(".")):
        self.fault = fault
        self.work = work
        self.clock = 0
        self.writes = []
        self.stage = []
        self.saved = list(s.offline.SEED)
        self.held = False

    def request(self, cmd):
        self.stage.append(cmd)
        if cmd == "lock":
            self.held = True
        elif cmd == "held":
            assert self.held
        elif cmd == "release":
            if self.fault == "release":
                raise s.a.Failure("ロック解放失敗")
            self.held = False
        elif cmd == "rows":
            if self.fault == "owner":
                raise s.a.Failure("所有不一致")
            return {"rows": [list(pair) for pair in self.saved]}
        return {}

    def request_limit(self, msg, markers, timeout):
        self.mutation_row["send_state"] = "送信済み"
        arg = msg["params"]["arguments"]
        step = arg["step"] if "step" in arg else arg["lane"]
        self.writes.append((msg["id"], step))
        self.events = []
        if step in s.offline.READ_EXPECTED:
            n, keys, label = s.offline.READ_EXPECTED[step]
            rows = [dict(request_id=n, id=k, label=label) for k in keys]
            return result(dict(lane=step, direct=rows, nested=rows))
        if step in ("good", "duplicate"):
            self.events = [{"level": "DEBUG", "msg": "sql_mutation_completed", "api": "pair",
                            "file": str(self.work / f), "rows_affected": 1}
                           for f in (("first.sql", "second.sql") if step == "good" else ("first.sql",))]
            if step == "duplicate":
                self.events.append(console("cause-unknown" if self.fault == "duplicate" else "t08-sqlserver-duplicate"))
                return s.t05.ERROR
            self.saved.extend([(31, "正常一"), (32, "正常二")])
            return result({"success": True, "status": 200, "result": {}})
        if step == "nowait" and self.fault != "no_lock":
            assert self.held
            self.events = [console("server-lock-timeout")]
            return s.t05.ERROR
        if step == "deadline":
            assert self.held and timeout == 65
            if self.fault == "watch":
                raise s.a.Failure("時間上限")
            if self.fault == "partial":
                return result({"rows": [{"id": 1}]})
            self.clock += 2 if self.fault == "early" else 30
            labels = ["prior-one", "enter-target/19", "sql-deadline"]
            if self.fault in ("unknown", "lock_timeout"):
                labels[-1] = "cause-unknown" if self.fault == "unknown" else "server-lock-timeout"
            if self.fault == "missing_prior":
                labels.pop(0)
            self.events = list(map(console, labels))
            for evt in self.events:
                evt["time"] = "2026-12-21T09:00:" + ("30" if evt["message"] == "sql-deadline" and self.fault != "late_enter" else "00") + "+09:00"
            if self.fault == "residual":
                self.saved.append((51, "期限取消"))
            return s.t05.ERROR
        if step == "recover":
            assert self.held
            return result({"health": [{"spid": 3, "depth": 1, "state": 0 if self.fault == "recover" else 1, "lock_wait": -1}]})
        count = 0 if step == "before" and self.fault == "baseline" else 1
        return result({"rows": [{"id": count, "label": "制御"}]})

    def logs(self, markers):
        return self.events


class CombinedTests(unittest.TestCase):
    def exercise(self, fault, report):
        peer = Peer(fault)
        self.peer = peer
        with patch.object(s.time, "monotonic", side_effect=lambda: peer.clock):
            s.sequence(peer, peer, Path("."), [], report)

    def test_complete(self):
        report = {"runs": [], "observer_session": 8}
        self.exercise("", report)
        self.assertEqual([r["id"] for r in report["runs"]], list(range(4, 20)))
        self.assertEqual((report["A"], report["B"], report["final"]["count"]), ("PASS", "PASS", 8))
        self.assertEqual(self.peer.stage.count("rows"), 21)
        self.assertEqual([c for c in self.peer.stage if c != "rows"], ["lock", "held", "held", "held", "release"])
        self.assertTrue(all(r["response_received"] for r in report["runs"]))

    def test_stops(self):
        cases = {"baseline": "before", "no_lock": "nowait", "unknown": "deadline", "lock_timeout": "deadline",
                 "partial": "deadline", "watch": "deadline", "early": "deadline", "missing_prior": "deadline", "late_enter": "deadline",
                 "recover": "recover", "release": "recover", "owner": None, "residual": "after", "duplicate": "duplicate"}
        for fault, last in cases.items():
            with self.subTest(fault=fault):
                report = {"runs": [], "observer_session": 8}
                with self.assertRaises(s.a.Failure):
                    self.exercise(fault, report)
                sent = self.peer.writes
                self.assertEqual(sent[-1][1] if sent else None, last)
                self.assertEqual(len(sent), len(set(n for n, _ in sent)))
                if fault == "watch":
                    self.assertFalse(report["runs"][-1]["response_received"])
                if fault == "owner":
                    self.assertEqual(report["runs"][-1]["send_state"], "未送信")
                if fault == "residual":
                    self.assertTrue(report["final"]["id_51"])

    def test_privacy_and_forms(self):
        original = s.t05.ERROR
        for changed in (dict(original, isError=1), dict(original, extra=True), result({"private": "synthetic-secret"})):
            report = {"runs": []}
            peer = Peer()
            with patch.object(peer, "request_limit", return_value=changed), patch.object(peer, "logs", return_value=[]):
                with self.assertRaises(s.a.Failure):
                    s.invoke(peer, report, "B", "deadline_case", {"step": "deadline"}, ["synthetic-secret"],
                             lambda r, logs, row: s.check_b(r, logs, "deadline", row, 5), 65)
            self.assertNotIn("synthetic-secret", json.dumps(report))
        with self.assertRaisesRegex(s.a.Failure, "privacy"):
            s.a.inspect_json(console("synthetic-secret"), ["synthetic-secret"])

    def test_monitor_kills_and_reaps(self):
        # 製品の代わりに、応答を返さない隔離子プロセスを起動する。
        with tempfile.TemporaryDirectory() as tmp:
            report = {}
            popen = subprocess.Popen
            def stalled(cmd, **kwargs):
                return popen([sys.executable, "-I", "-c", "import time; time.sleep(20)"], **kwargs)
            def wait_init(session, *args):
                session.request(s.a.INIT, [], 0.1)
            with patch.object(runner.subprocess, "Popen", stalled), patch.object(s, "handshake", wait_init):
                with self.assertRaisesRegex(s.a.Failure, "時間上限"):
                    runner.run_product(Path(tmp), {}, None, [], [], [], report)
            self.assertTrue(report["forced"] and report["reaped"])
            self.assertNotEqual(report["exit_code"], 0)

    def test_saved_stop_and_cleanup(self):
        from contextlib import ExitStack, redirect_stdout
        import io
        from unittest.mock import Mock
        # 実行器の保存・finallyを通す。両子と認証入力は合成。
        for fault in ("identity", "release", "cleanup", "both", "interrupt", "check"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp, ExitStack() as stack:
                observer = Mock()
                observer.request.side_effect = lambda cmd: ({"ready": True} if cmd == "startup" else
                    {"reference_match": fault != "identity", "session": 9})
                if fault in ("both", "cleanup"):
                    observer.close.side_effect = s.a.Failure("後始末応答なし")
                def fake_observer(args, env, markers, report):
                    if fault not in ("both", "cleanup"):
                        def close():
                            report.update(observer_reaped=True, observer_exit=0,
                                          observer_cleanup={"lock_state": "not_started", "connection_released": True,
                                                            "pool_closed": True, "tables": dict.fromkeys(("gate", "items"), "not_created")})
                            if fault == "release":
                                report["release_unconfirmed"] = "release"
                        observer.close.side_effect = close
                    return observer
                product = Mock()
                if fault in ("release", "both"):
                    product.side_effect = s.a.Failure("制御ロック未解放")
                if fault == "interrupt":
                    product.side_effect = KeyboardInterrupt()
                for obj, name, value in [
                    (s.b, "ROOT", Path(tmp)), (s, "verify", lambda: {}), (s, "build", lambda work: Path(__file__)),
                    (s, "Observer", fake_observer), (runner, "run_product", product),
                    (runner.ssl, "SSLContext", Mock()), (s.b, "read_password", lambda: "synthetic-secret"),
                    (runner.sys.stdin, "isatty", lambda: True), (runner.sys.stderr, "isatty", lambda: True),
                    (runner.platform, "system", lambda: "Darwin"), (runner.platform, "machine", lambda: "arm64"),
                ]:
                    stack.enter_context(patch.object(obj, name, value))
                stack.enter_context(redirect_stdout(io.StringIO()))
                # 単独起動用に設定されるumaskを試験後に戻す。
                old_mask = runner.os.umask(0o077)
                stack.callback(runner.os.umask, old_mask)
                mode = "check" if fault == "check" else "live"
                self.assertEqual(runner.run(mode), 0 if mode == "check" else 1)
                raw = next(Path(tmp).glob(f"t08-{mode}-*/result.json")).read_text()
                self.assertNotIn("synthetic-secret", raw)
                record = json.loads(raw)
                self.assertTrue(record["fixtures_removed"])
                self.assertEqual(product.call_count, int(fault not in ("identity", "check")))
                self.assertEqual(observer.close.call_count, 1)
                self.assertEqual(record["cleanup"], "未確認" if fault in ("both", "release", "cleanup") else "確認済み")
                if mode == "check":
                    self.assertEqual((record["status"], record["runs"], record["objects"]), ("completed", [], {}))
                if fault in ("both", "release"):
                    self.assertEqual(record["reason"], "制御ロック未解放")
                if fault == "interrupt":
                    self.assertEqual(record["status"], "interrupted")

    def test_owned_sql(self):
        import sqlite3
        from contextlib import closing
        with tempfile.TemporaryDirectory() as tmp, closing(sqlite3.connect(":memory:")) as db:
            token = "1" * 32
            name = "##nyanql_t08_" + token + "_items"
            db.execute(f"CREATE TABLE [{name}](id INTEGER PRIMARY KEY, label TEXT NOT NULL)")
            db.create_function("OBJECT_ID", 2, lambda n, kind: -7 if (n, kind) == ("tempdb.." + name, "U") else None)
            for ids, want in (({}, 0), ({"items": 42}, 0), ({"items": -7}, 1)):
                s.write_sql(Path(tmp), token, ids)
                stmt = (Path(tmp) / "first.sql").read_text().replace("N'", "'")
                self.assertEqual(db.execute(stmt).rowcount, want)
            self.assertEqual(db.execute(f"SELECT id,label FROM [{name}]").fetchall(), [(1, "x")])

    def test_observer_frames_and_stop(self):
        import io
        from unittest.mock import Mock
        import control
        for reply, label, can_cleanup in [
            ({"ok": False, "stage": "connect"}, "観測器・connect", True),
            ({"ok": False, "stage": "setup"}, "観測器・setup", True),
            ({"ok": False}, "未知の原因", False),
            ({"ok": False, "stage": "command"}, "未知の原因", False),
            ({"ok": True, "ready": True, "extra": 1}, "応答項目", False),
            ({"ok": 1, "ready": True}, "応答形式", False),
            ({"ok": False, "stage": "synthetic-secret"}, "privacy", False),
        ]:
            with self.subTest(label=label):
                child = Mock(stdin=io.BytesIO(), stdout=io.BytesIO())
                report = {"observer_events": []}
                with patch.object(control.subprocess, "Popen", return_value=child), patch.object(
                        control, "read_reply", return_value=reply):
                    obs = s.Observer(["live"], {}, ["synthetic-secret"], report)
                    with self.assertRaisesRegex(s.a.Failure, label):
                        obs.request("startup")
                    self.assertEqual(obs.sync, can_cleanup)
                    with self.assertRaises(s.a.Failure):
                        obs.request("create")
                    self.assertEqual(child.stdin.getvalue(), b"")
                    self.assertNotIn("synthetic-secret", json.dumps(report))

    def test_parent_readonly(self):
        import io
        import control
        from unittest.mock import Mock
        child = Mock(stdin=io.BytesIO())
        with patch.object(control.subprocess, "Popen", return_value=child):
            obs = s.Observer(["check"], {}, [], {"observer_events": []})
            obs.sync = True
            for command in ("authorize 9", "create", "lock", "rows", "release"):
                with self.assertRaisesRegex(s.a.Failure, "読み取り専用"):
                    obs.request(command)
            self.assertEqual(child.stdin.getvalue(), b"")

    def test_mac_preflight(self):
        import shutil
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            fake = root / "bin"
            fake.mkdir()
            trace = root / "calls"
            ca = root / "ca"
            ca.write_text("synthetic fixture")
            commit = "b" * 40
            def shim(name, script):
                path = fake / name
                path.write_text("#!/bin/bash\n" + script)
                path.chmod(0o700)
            shim("git", """case "$fault:$*" in
  'status_empty:status --porcelain') exit 128 ;;
  'status_output:status --porcelain') echo changed; exit 128 ;;
  'branch:rev-parse --abbrev-ref HEAD') echo feature/sqlserver; exit 128 ;;
  'head:rev-parse HEAD'|'upstream_hash:rev-parse @{u}') echo "$approved"; exit 128 ;;
  'upstream:rev-parse --abbrev-ref --symbolic-full-name @{u}') echo origin/feature/sqlserver; exit 128 ;;
esac
case "$*" in
  'rev-parse --abbrev-ref HEAD') echo feature/sqlserver ;;
  'rev-parse --abbrev-ref --symbolic-full-name @{u}') echo origin/feature/sqlserver ;;
  'status --porcelain') if test "$fault" = dirty; then echo changed; fi ;;
  *) echo "$approved" ;;
esac
""")
            shim("uname", "echo 'Darwin arm64'")
            shim("go", """if test "$1" = version; then echo 'go version go1.27.4 darwin/arm64'; else echo 'github.com/microsoft/go-mssqldb v1.12.0'; fi""")
            shim("lsof", """if test "$fault" = other; then echo cssh-agent; else echo cssh; fi
if test "$fault" != absent; then echo n127.0.0.1:11433; fi""")
            shim("python3", """if [[ "$*" == *run_live.py* ]]; then echo "${!#}" >> "$trace"; printf '%s\\n' password db >> "$downstream"; test "$fault" != child; else test "$fault" != digest; fi""")
            src = (s.HERE / "run_mac.sh").read_text()
            script = root / "preflight.sh"
            script.write_text(src.replace("/Users/tota/workspace/codex/NyanQL", tmp)
                              .replace("$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3", str(fake / "python3"))
                              .replace("$HOME/.config/nyanql-probe/ca.pem", str(ca))
                              .replace("/private/tmp/nyanql-t07-go.WAnSJckb", str(root / "cache")))
            for shell in ("bash", "zsh"):
                path = shutil.which(shell)
                if not path:
                    continue
                git_faults = ("status_empty", "status_output", "branch", "head", "upstream", "upstream_hash")
                for fault, args, called, ok in [("", [], ["live"], True), ("", ["check"], ["check"], True),
                        ("", [""], [], False), ("", ["unexpected"], [], False), ("dirty", [], [], False),
                        ("digest", [], [], False), ("other", [], [], False), ("absent", [], [], False),
                        ("child", [], ["live"], False)] + [
                            (failure, [mode], [], False) for failure in git_faults for mode in ("live", "check")]:
                    with self.subTest(shell=shell, fault=fault, args=args):
                        trace.write_text("")
                        downstream = root / "downstream"
                        downstream.write_text("")
                        env = {"PATH": str(fake) + ":/usr/bin:/bin", "fault": fault, "approved": commit, "trace": str(trace),
                               "downstream": str(downstream)}
                        out = subprocess.run([path, script, commit, *args], env=env, capture_output=True, text=True, timeout=8)
                        if fault in git_faults:
                            self.assertNotIn("2. macOS", out.stdout)
                            self.assertIn("取得できません", out.stderr)
                        self.assertEqual(trace.read_text().splitlines(), called)
                        self.assertEqual(downstream.read_text().splitlines(), ["password", "db"] * len(called))
                        self.assertEqual(out.returncode == 0, ok)
                        self.assertIn("T08_exit=" + str(out.returncode), out.stdout)
