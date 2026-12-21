"""T08-C再レビュー。OSパイプとsocketpairを決めた観測点で操作する。"""
import io
import json
import os
from pathlib import Path
import select
import selectors
import socket
import tempfile
import unittest
from contextlib import ExitStack
from types import SimpleNamespace
from unittest.mock import Mock, patch

import cases
from common import Failure, HERE, b, t05
from relay import Relay
import t08c_live as live


def pair(stack):
    return tuple(stack.enter_context(sock) for sock in socket.socketpair())


def streams(stack):
    r, w = os.pipe()
    return (stack.enter_context(os.fdopen(r, "rb", buffering=0)),
            stack.enter_context(os.fdopen(w, "wb", buffering=0)))


def paired_relay(stack, report):
    # 実装の中継・切断を使い、外部への待受・接続をsocketpairで置き換える。
    relay = Relay.__new__(Relay)
    relay.listener, _ = pair(stack)
    relay.front, client = pair(stack)
    relay.back, server = pair(stack)
    relay.report, relay.generation = report, 1
    relay.permit = relay.sent_up = relay.hold_up = relay.hold_down = relay.ending = False
    relay.on_reply = None
    return relay, client, server


SEED = [[1, 100, 7]]
FIRST = SEED + [[2, 501, 11], [3, 501, 22]]


def exercise(case, fault=None, change=None, *, visible_rows=FIRST, late=False):
    """製品と観測SQLを模擬。実際のdrive・Session・Relayが判定する。"""
    report = dict(observer_session=59, runs=[], relay_events=[])
    route = next(item for item in cases.CASES if item[0] == case)
    pending = case.startswith("D02")
    with ExitStack() as stack:
        relay, client, server = paired_relay(stack, report)
        stdout, output = streams(stack)
        stderr, errors = streams(stack)
        child = SimpleNamespace(stdout=stdout, stderr=stderr, stdin=io.BytesIO(), poll=lambda: None)
        session = cases.Session(child, stack.enter_context(selectors.DefaultSelector()), relay)
        frame = json.dumps(dict(jsonrpc="2.0", id=5, result=t05.ERROR)).encode() + b"\n"
        trigger = {"wait": False, "injected": False}
        calls = []
        normal_rows = 0

        def inject_fault():
            if fault == "full":
                output.write(frame)
            elif fault == "partial":
                output.write(frame[:8])
            elif fault in ("db_eof", "db_data_fin"):
                if fault == "db_data_fin":
                    server.sendall(b"R")
                server.shutdown(socket.SHUT_WR)
            elif fault == "stdout_eof":
                output.close()
            elif fault == "product_exit":
                child.poll = lambda: 1
            elif fault == "front_fin":
                client.shutdown(socket.SHUT_WR)

        def sync_point():
            assert not trigger["injected"]
            trigger["injected"] = True
            if pending:
                client.sendall(b"U")
            if not late:
                inject_fault()

        original_event = relay.event
        def event(kind):
            original_event(kind)
            if late and kind in ("next_request_held", "reply_held"):
                inject_fault()

        def read(mode):
            nonlocal normal_rows
            if mode == "visible":
                if not pending and not trigger["injected"]:
                    sync_point()
                return SEED if pending else visible_rows
            if mode == "pending":
                return SEED + [[2, route[1], 11]]
            normal_rows += 1
            if normal_rows <= 2 or pending:
                return SEED
            if change and normal_rows >= change[0]:
                return change[1]
            return visible_rows

        def health(session, number, markers, observer, relay, row, reconnect=False):
            calls.append("recover" if reconnect else "health")
            if reconnect:
                relay.recovery(lambda: None)
                relay.front, _ = pair(stack)
                relay.back, _ = pair(stack)
                relay.generation += 1
                relay.permit = False
                relay.event("connected")
            row.update(send_state="送信済み", response_received=True, health_match=True, generation=relay.generation, session=70+relay.generation)

        original_send = session.send_tool
        def send(row, tool, args):
            calls.append("write")
            original_send(row, tool, args)
            client.sendall(b"S")
            first = dict(level="DEBUG", msg="sql_mutation_completed", api="pair",
                         file=str(HERE / "first.sql"), rows_affected=1)
            def progress_log(message):
                return dict(level="DEBUG", msg="script_console", message=message)
            logs = [progress_log("t08c-tx-ok"), first if case == "D02-multi" else progress_log("t08c-first-one")]
            if not pending:
                logs.append(progress_log("t08c-second-one"))
            for entry in logs:
                errors.write(json.dumps(entry).encode() + b"\n")

        original_service = relay.service
        def service(ready):
            original_service(ready)
            if server in select_now([server]) and server.recv(1) == b"S":
                server.sendall(b"R")

        original_select = select.select
        def select_now(fds):
            return original_select(fds, [], [], 0)[0]

        def wait(readers, writers, exceptional, timeout=None):
            # D02の先行成功判定後、次の上りを待つselectの入口で注入する。
            if trigger["wait"] and not trigger["injected"] and relay.front in readers and timeout and timeout > 0:
                sync_point()
            return original_select(readers, writers, exceptional, timeout)

        original_progress = cases.first_progress
        def progress(*args):
            ok = original_progress(*args)
            if pending and ok:
                trigger["wait"] = True
            return ok

        original_disconnect = relay.disconnect
        def disconnect(why):
            if why == "fault_cut":
                # D02の上り、D05の下りが保留されたままであることを相手側でも検査。
                if pending:
                    assert server not in select_now([server])
                else:
                    assert client not in select_now([client])
            original_disconnect(why)
            if why == "fault_cut" and fault != "full":
                if not output.closed:
                    output.write(frame[8:] if fault == "partial" else frame)

        for obj, name, value in ((cases, "CASES", (route,)), (cases, "health", health),
                                 (session, "send_tool", send), (relay, "service", service), (relay, "event", event),
                                 (relay, "disconnect", disconnect), (select, "select", wait),
                                 (cases, "first_progress", progress)):
            stack.enter_context(patch.object(obj, name, value))
        try:
            cases.drive(session, relay, SimpleNamespace(rows=read), HERE, [], report)
        except Failure as exc:
            reason = str(exc)
        else:
            reason = None
        # 相手に実際に届いたペイロードも検査。EOFの読み取り可能状態は許す。
        remote = server if pending else client
        if remote in select_now([remote]):
            assert remote.recv(1, socket.MSG_PEEK) == b""
        return reason, report, calls


def diagnostic_run(error, *, unsafe=None, cleanup_error=False, observer_factory=None, drive_case=None):
    """模擬子を実際に終了・回収し、診断開始時のFDと呼出順を調べる。"""
    events = []
    with tempfile.TemporaryDirectory() as tmp, ExitStack() as stack:
        root = Path(tmp)
        fixture = root / "fixture"
        fixture.write_text("#!/bin/sh\nexec /bin/cat\n")
        fixture.chmod(0o700)
        initial_mask = os.umask(0o077)
        stack.callback(os.umask, initial_mask)
        def make_relay(report):
            relay, _, _ = paired_relay(stack, report)
            relay.port = 18000  # 模擬子は接続しない。
            fds = relay.front, relay.back, relay.listener
            def inspect(command):
                events.append((command, report.get("reaped"), [fd.fileno() < 0 for fd in fds]))
                if unsafe == "diagnosis":
                    raise Failure("診断読取り対照")
                return SEED
            obs.rows.side_effect = inspect
            real_close = relay.close
            def close():
                if unsafe == "relay":
                    failed_socket = Mock(wraps=relay.back)
                    failed_socket.close.side_effect = OSError()
                    relay.back = failed_socket
                try:
                    real_close()
                finally:
                    events.append(("release", report.get("reaped"), [fd.fileno() < 0 for fd in fds]))
            relay.close = close
            def finish():
                events.append(("cleanup", report.get("reaped"), [fd.fileno() < 0 for fd in fds]))
                if cleanup_error:
                    raise Failure("観測器後始末対照")
                report.update(observer_exit=0, observer_reaped=True, observer_cleanup=dict(
                    tx_safe=True, connection_released=True, pool_closed=True, table="dropped_absent"))
            obs.close.side_effect = finish
            def request(cmd):
                report["observer_events"].append(dict(command=cmd, ok=True))
                return {"startup": {"ready": True}, "identity": {"spid": 59, "match": True}, "create": {"object_id": 88}}[cmd]
            obs.request.side_effect = request
            return relay

        obs = Mock(sync=unsafe != "sync", rejected=unsafe == "rejected")
        def stop(session, relay, observer, work, markers, report):
            report["runs"].append(dict(status="FAIL"))
            if unsafe == "owner":
                report.pop("object_id")
            raise error
        run_product = live.product
        def product(work, env, relay, report, markers, setup):
            try:
                run_product(work, env, relay, report, markers, setup)
            finally:
                if unsafe == "reap":
                    report.pop("reaped", None)
        def handshake(session, observer, tools, private, markers, report):
            report["product_session"] = 70
            if observer_factory is not None:
                observer.request("authorize 70")
        for obj, name, replacement in ((live.platform, "system", lambda:"Darwin"), (live.platform, "machine", lambda:"arm64"),
                (live, "verify", lambda:{}), (live, "build", lambda _:fixture), (b, "ROOT", root),
                (live.a, "BINARY", "fixture"), (live, "tunnel_owner", lambda:1),
                (live.ssl, "SSLContext", Mock()), (live.sys.stdin, "isatty", lambda:True),
                (live.sys.stderr, "isatty", lambda:True), (b, "read_password", lambda:"synthetic-only"),
                (live, "Relay", make_relay), (live, "Observer", observer_factory or (lambda *_:obs)), (live.ab, "handshake", handshake),
                (live, "drive", drive_case or stop), (live, "product", product)):
            stack.enter_context(patch.object(obj, name, replacement))
        stack.enter_context(patch("builtins.print"))
        with patch("common.LIVE_HISTORY", {}):  # 隔離した空の保管先。
            code = live.run("a" * 40)
        result, = root.glob("t08-c-live-*/result.json")
        return code, json.loads(result.read_text()), events


class CutReviewTests(unittest.TestCase):
    def test_pipe_and_connection_order(self):
        faults = {"full": "stdoutデータ", "partial": "stdoutデータ", "db_eof": "DB側EOF", "db_data_fin": "DB側EOF",
                  "stdout_eof": "stdout EOF", "product_exit": "製品終了", "front_fin": "製品側EOF"}
        for case, _, _ in cases.CASES:
            for fault, expected in faults.items():
                for late in (False, True):
                    with self.subTest(case=case, fault=fault, final=late):
                        reason, report, calls = exercise(case, fault, late=late)
                        self.assertIn(expected, reason)
                        self.assertEqual(calls, ["health", "write"])
                        row, = report["runs"]
                        self.assertEqual(row["status"], "FAIL")
                        self.assertIs(row["cut_check"]["ok"], False)
                        events = [e["event"] for e in report["relay_events"]]
                        self.assertEqual(events[-1], "precut_rejected")
                        self.assertNotIn("fault_cut", events)
                        self.assertNotIn("recovery_sent", events)
                        if late:
                            self.assertEqual(row["cut_check"]["stage"], "切断直前")

    def test_normal_cut(self):
        for case, _, _ in cases.CASES:
            with self.subTest(case=case):
                reason, report, calls = exercise(case)
                self.assertIsNone(reason)
                self.assertEqual(calls, ["health", "write", "recover", "health"])
                row, = report["runs"]
                self.assertEqual(row["status"], "PASS")
                self.assertIs(row["cut_check"]["ok"], True)
                self.assertEqual([e["event"] for e in report["relay_events"]][-5:],
                                 ["precut_checked", "fault_cut", "error_received", "recovery_sent", "connected"])

    def test_commit_identity_at_every_observation(self):
        reason, report, _ = exercise("D05", change=(3, SEED + [[4, 501, 11], [5, 501, 22]]))
        self.assertIn("初回確定→切断直前", reason)
        self.assertEqual(report["runs"][0]["visible_ids"], [1, 2, 3])
        spaced = SEED + [[11, 501, 11], [53, 501, 22]]
        reason, report, _ = exercise("D05", visible_rows=spaced)
        self.assertIsNone(reason)
        self.assertEqual(report["final_rows"], [1, 11, 53])
        self.assertEqual(report["runs"][0]["visible_ids"], [1, 11, 53])
        for n, interval in enumerate(("初回確定→切断直前", "切断直前→切断後", "切断後→回復後", "回復後→最終確認"), 3):
            for changed in (SEED + [[21, 501, 11], [53, 501, 22]], SEED + [[11, 501, 11], [54, 501, 22]],
                            SEED + [[21, 501, 11], [54, 501, 22]], [[3, 100, 7]] + spaced[1:], spaced[:2],
                            spaced + [spaced[-1]], [spaced[0], spaced[2]], SEED + [[11, 501, 11], [53, 501, 11]]):
                with self.subTest(read=n, rows=changed):
                    reason, report, calls = exercise("D05", change=(n, changed), visible_rows=spaced)
                    self.assertIn(interval, reason)
                    record = report if n == 6 else report["runs"][0]
                    self.assertEqual(record["observation_mismatch"], interval)
                    self.assertEqual(calls.count("write"), 1)
                    if n <= 4:
                        self.assertNotIn("recover", calls)
        for bad in (SEED + [[2, 501, 11]], FIRST + [FIRST[-1]], [[4, 100, 7]] + FIRST[1:]):
            reason, report, _ = exercise("D05", visible_rows=bad)
            self.assertIn("操作前→初回確定", reason)
            self.assertNotIn("visible_ids", report["runs"][0])

    def test_diagnostic_order_and_first_failure(self):
        for error in (Failure("先行成功進捗"), KeyboardInterrupt()):
            for cleanup_error in (False, True):
                with self.subTest(reason=t05.failure(error), cleanup=cleanup_error):
                    code, report, events = diagnostic_run(error, cleanup_error=cleanup_error)
                    self.assertEqual(code, 1)
                    self.assertEqual(report["reason"], t05.failure(error))
                    self.assertEqual(report["runs"][0]["first_failure"], report["reason"])
                    self.assertEqual(events, [(cmd, True, [True] * 3) for cmd in ("release", "rows", "cleanup")])
                    self.assertEqual(report["diagnostic"]["observed"], 1)
                    self.assertEqual(report["cleanup"], "未確認" if cleanup_error else "確認済み")
                    self.assertIs(report["fixtures_removed"], True)

    def test_diagnostic_guards(self):
        for unsafe, why in (("relay", "中継解放未確認"), ("reap", "製品終了・回収未確認"),
                            ("sync", "観測器同期未確認"), ("owner", "所有ID未確認"), ("rejected", "観測器拒否済み")):
            with self.subTest(unsafe=unsafe):
                code, record, events = diagnostic_run(Failure("先行成功進捗"), unsafe=unsafe)
                self.assertEqual(code, 1)
                self.assertEqual(record["reason"], "先行成功進捗")
                self.assertEqual(record["diagnostic_skipped"], why)
                self.assertNotIn("diagnostic", record)
                self.assertEqual([e[0] for e in events], ["release", "cleanup"])
                if unsafe == "relay":
                    self.assertFalse(record["relay_release"]["back"])
                    self.assertTrue(record["relay_release"]["listener"])
                    self.assertIn("relay_cleanup_failure", record)
                    self.assertEqual(record["cleanup"], "未確認")
        _, record, events = diagnostic_run(KeyboardInterrupt(), unsafe="diagnosis")
        self.assertEqual(record["reason"], "中断")
        self.assertEqual(record["diagnosis_failure"], "診断読取り対照")
        self.assertEqual([e[0] for e in events], ["release", "rows", "cleanup"])
