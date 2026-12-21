"""T10 stdioの送信境界を、ローカルのパイプと一時SQLiteで照合する。"""
import contextlib
import json
import os
from pathlib import Path
import selectors
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from unittest.mock import patch

import t10
from t10data import CASES, COLUMNS, FIELDS, a, b, expand


def encode_result(number, result):
    return json.dumps({"jsonrpc": "2.0", "id": number, "result": result}).encode() + b"\n"


def tool_result(body):
    return {"content": [{"type": "text", "text": json.dumps(body, ensure_ascii=False)}],
            "structuredContent": body}


def saved_request(i):
    case = CASES[i - 1]
    return b.request("tools/call", 4 + 2 * (i - 1), name="a_save", arguments={
        "case_key": 100 + i, "column": case["column"],
        "payload": json.dumps(expand(case["input"]), ensure_ascii=False)})


def tools_list():
    result = []
    for lane in ("a", "b"):
        for op, fields in FIELDS.items():
            props = {k: {"type": "integer" if type(v) is int else "string"} for k, v in fields.items()}
            props["nyan_mode"] = {"type": "string", "enum": ["", "checkOnly"]}
            result.append({"name": lane + "_" + op, "inputSchema": {"type": "object", "properties": props}})
    return {"tools": result}


EARLY = ("next", "duplicate", "foreign", "common", "fragment", "eof", "exit", "stderr", "secret")
BLOCKED = ("full", "partial")


def fill_pipe(fd):
    filled = 0
    for block in (b" " * 4096, b" "):
        while True:
            try:
                filled += os.write(fd, block)
            except BlockingIOError:
                break
    return filled


def peer(mode, trace, control, ack):
    # 合成製品が受け取った要求だけを記録。親の送信記録とは独立に数える。
    def log(event):
        print(json.dumps(event), file=sys.stderr, flush=True)
    log({"msg": "starting", "binary_version": a.VERSION, "go_version": "go1.27.4"})
    with contextlib.closing(sqlite3.connect("offline.sqlite", isolation_level=None)) as db, trace.open("a", buffering=1) as history:
        for raw in sys.stdin.buffer:
            msg = json.loads(raw)
            number = msg.get("id")
            method = msg["method"]
            print(number if number is not None else "notification", file=history)
            if method == "initialize":
                out = {"protocolVersion": t10.t05.output.PROTOCOL, "serverInfo": {"name": "t10", "version": a.VERSION},
                       "capabilities": {"tools": {}}}
            elif method == "notifications/initialized":
                continue
            elif method == "tools/list":
                out = tools_list()
            else:
                lane, op = msg["params"]["name"].split("_")
                args = msg["params"]["arguments"]
                key, col = args["case_key"], args["column"]
                assert col in COLUMNS
                table, = db.execute("SELECT name FROM sqlite_master WHERE type='table'").fetchone()
                if op == "save":
                    db.execute(f"INSERT INTO [{table}](case_key,[{col}]) VALUES(?,?)", (key, json.loads(args["payload"])))
                    out = tool_result({"write": {} if lane == "a" else {"rowsAffected": 1}})
                else:
                    k, v = db.execute(f"SELECT case_key,[{col}] FROM [{table}] WHERE case_key=?", (key,)).fetchone()
                    if col == "b" and v is not None:
                        v = bool(v)
                    kind = {type(None): "null", str: "string", int: "number", bool: "boolean"}[type(v)]
                    out = tool_result({"row": {"case_key": k, "cell": v}, "js_type": kind})
            if number == 6 and mode == "next":
                os.write(ack, b"!")  # 観測はSQLiteの自動Commit後に行う。
            elif not (number == 34 and mode == "no_reply"):
                sys.stdout.buffer.write(encode_result(number, out))
                sys.stdout.buffer.flush()
            if number == 33 and mode in BLOCKED:
                assert os.read(control, 1) == b"!"
                if mode == "partial":
                    assert len(os.read(0, 4096)) == 4096
                os.write(ack, b"!")
                os.read(control, 1)  # 親が製品を回収するまでstdinの読取りを止める。
            if number == 5 and mode in EARLY:
                assert os.read(control, 1) == b"!"
                early = {
                    "next": encode_result(6, tool_result({"write": {}})),
                    "duplicate": encode_result(5, out),
                    "foreign": encode_result(99, out),
                    "common": encode_result(6, {"isError": True, "content": [{"type": "text", "text": "Tool execution failed"}]}),
                    "fragment": b'{"jsonrpc":',
                }
                if mode in early:
                    os.write(1, early[mode])
                elif mode in ("eof", "exit"):
                    os.close(1)
                elif mode == "stderr":
                    os.write(2, b"invalid log\n")
                elif mode == "secret":
                    os.write(2, b'{"msg":"sqlserver://T10-synthetic-only"}\n')
                else:
                    raise ValueError("合成条件")
                os.write(ack, b"!")
                if mode == "exit":
                    os._exit(0)
    log({"msg": "mcp_stdio_stopped"})


def run_order_case(mode, buffered=False, timeout=0.12):
    with tempfile.TemporaryDirectory() as tmp, contextlib.ExitStack() as resources:
        ctrl_r, ctrl_w = os.pipe()
        ack_r, ack_w = os.pipe()
        for fd in (ctrl_r, ctrl_w, ack_r, ack_w):
            resources.callback(os.close, fd)
        trace = Path(tmp) / "received"
        target = Path(tmp) / "result.json"
        watchdog_used = threading.Event()
        real_popen = subprocess.Popen
        real_session = t10.Session
        class TimedSession(real_session):
            def request(self, message, markers, normal_timeout):
                if message.get("id") == 34 and mode in (*BLOCKED, "no_reply"):
                    assert normal_timeout == 30
                    return super().request(message, markers, timeout)
                return super().request(message, markers, normal_timeout)

        def launch(command, **kw):
            child = real_popen([sys.executable, "-B", __file__, "peer", mode, str(trace), str(ctrl_r), str(ack_w)],
                               pass_fds=(ctrl_r, ack_w), **kw)
            if mode in (*BLOCKED, "no_reply"):
                def stop_hung_test():
                    watchdog_used.set()
                    child.kill()
                timer = threading.Timer(timeout + 5, stop_hung_test)
                timer.start()
                resources.callback(timer.join)
                resources.callback(timer.cancel)
            return child
        def session(*args):
            nonlocal current
            current = TimedSession(*args)
            return current
        def await_peer():
            with selectors.DefaultSelector() as ready:
                ready.register(ack_r, selectors.EVENT_READ)
                if not ready.select(3) or os.read(ack_r, 1) != b"!":
                    raise AssertionError("合成製品の観測同期")
        current = None
        reads = 0
        class Observer(t10.Local):
            def rows(self):
                nonlocal reads
                reads += 1
                if reads == 4 and mode == "next" and current.child.poll() is None:
                    await_peer()
                result = super().rows()
                if reads == 31 and mode in BLOCKED:
                    fill_pipe(current.child.stdin.fileno())
                    os.write(ctrl_w, b"!")
                    await_peer()
                if reads == 3 and mode in EARLY:
                    os.write(ctrl_w, b"!")
                    await_peer()
                    if mode == "exit":
                        current.child.wait(timeout=3)
                    if buffered:
                        current.pump(time.monotonic() + 1)
                return result
        with patch.object(t10.subprocess, "Popen", launch), patch.object(t10, "Session", session), patch.object(t10, "Local", Observer):
            rc = t10.execute(False, None, target, verified={})
        if watchdog_used.is_set():
            raise AssertionError("実行器が期限で停止せず外部監視が作動")
        return rc, json.loads(target.read_bytes()), trace.read_text().splitlines()


class Order(unittest.TestCase):
    def test_observation_before_next_request(self):
        for buffered in (False, True):
            for mode in ("next", "duplicate", "foreign", "common", "fragment"):
                with self.subTest(mode=mode, buffered=buffered):
                    self.assert_stopped(mode, buffered)

    def test_eof_exit_and_stderr(self):
        for mode in ("eof", "exit", "stderr", "secret"):
            with self.subTest(mode=mode):
                self.assert_stopped(mode)

    def assert_stopped(self, mode, buffered=False):
        rc, report, received = run_order_case(mode, buffered)
        self.assertEqual(rc, 1)
        self.assertEqual(received, ["1", "notification", "2", "4", "5"])
        self.assertEqual(len(report["runs"]), 3)
        last = report["runs"][-1]
        self.assertEqual((last["key"], last["send_state"], last["response_received"]), (102, "未送信", False))
        self.assertEqual(last["first_failure"], report["reason"])
        self.assertEqual((report["diagnostic_count"], report["diagnostic_matches_prior"]), (1, True))
        self.assertTrue(report["reaped"] and report["fixtures_removed"])
        self.assertEqual(report["cleanup"], "確認済み")
        self.assertNotEqual(report["privacy"], "PASS")
        if mode == "secret":
            self.assertEqual(report["privacy"], "FAIL")
            self.assertNotIn("T10-synthetic-only", json.dumps(report))

    def test_deadline_cleanup_and_peer_history(self):
        for mode, state, count in (("full", "未送信", 15), ("partial", "不明", 15), ("no_reply", "送信済み", 16)):
            with self.subTest(mode=mode):
                rc, report, received = run_order_case(mode)
                self.assertEqual(rc, 1)
                self.assertEqual(received, ["1", "notification", "2", *map(str, range(4, 35 if mode == "no_reply" else 34))])
                last = report["runs"][-1]
                self.assertEqual((len(report["runs"]), last["case"], last["send_state"]), (31, "C16", state))
                self.assertFalse(last["response_received"])
                self.assertEqual(report["reason"], last["first_failure"])
                self.assertEqual(report["reason"], "時間上限")
                self.assertEqual(report["diagnostic_count"], count)
                self.assertEqual(report["diagnostic_matches_prior"], count == 15)
                self.assertEqual(report["diagnostic_matches_attempt"], count == 16)
                self.assertTrue(report["reaped"] and report["forced"] and report["fixtures_removed"])
                self.assertEqual(report["cleanup"], "確認済み")



class WriteBoundary(unittest.TestCase):
    # 実パイプに限定し、最初の短いwriteと次のwriteの間に子からのイベントを同期させる。
    def exercise(self, mode):
        code = """
import json, os, sys
mode, ack = sys.argv[1], int(sys.argv[2])
start = os.read(0, 97)
if mode == 'exit':
    sys.exit(7)
if mode == 'epipe':
    os.close(0)
elif mode == 'stdout':
    os.write(1, b'{"partial":')
elif mode == 'stderr':
    os.write(2, b'{"msg":"bad","level":"ERROR"}\\n')
elif mode == 'benign':
    os.write(2, b'{"msg":"progress"}\\n')
os.write(ack, b'!')
if mode in ('epipe', 'stdout', 'stderr'):
    import time
    time.sleep(5)
else:
    raw = start + sys.stdin.buffer.readline()
    request = json.loads(raw)
    reply = {'jsonrpc':'2.0','id':request['id'],'result':{'bytes':len(raw)}}
    os.write(1, json.dumps(reply).encode()+b'\\n')
    sys.stdin.buffer.read()
"""
        r, w = os.pipe()
        with contextlib.ExitStack() as resources:
            resources.callback(os.close, r)
            resources.callback(os.close, w)
            io = resources.enter_context(selectors.DefaultSelector())
            p = resources.enter_context(subprocess.Popen([sys.executable, "-c", code, mode, str(w)],
                    pass_fds=(w,), stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE))
            resources.callback(lambda: p.kill() if p.poll() is None else None)
            session = t10.Session(p, io, [])
            row = {"send_state": "未送信"}
            session.mutation_row = row
            message = saved_request(16)
            expected = json.dumps(message).encode() + b"\n"
            written = bytearray()
            real_write = os.write

            def short_write(fd, data):
                n = real_write(fd, data[:97])
                first = not written
                written.extend(data[:n])
                if first:
                    if mode == "exit":
                        p.wait(timeout=2)
                    else:
                        with selectors.DefaultSelector() as ready:
                            ready.register(r, selectors.EVENT_READ)
                            self.assertTrue(ready.select(2))
                        self.assertEqual(os.read(r, 1), b"!")
                return n

            with patch.object(os, "write", short_write):
                if mode == "benign":
                    result = session.request(message, [], 2)
                    self.assertEqual(result, {"bytes": len(expected)})
                    self.assertEqual(written, expected)
                    self.assertEqual(session.logs(), [{"msg": "progress"}])
                    self.assertEqual(row["send_state"], "送信済み")
                else:
                    reason = {"stdout": "余分なstdout", "stderr": "異常ログ", "epipe": "stdin切断",
                              "exit": "終了|先行EOF"}[mode]
                    with self.assertRaisesRegex(a.Failure, reason):
                        session.request(message, [], 2)
                    self.assertEqual(written, expected[:97])
                    self.assertEqual(row["send_state"], "不明")

    def test_full_pipe_long_requests(self):
        for i in (15, 16):
            with self.subTest(case=i), selectors.DefaultSelector() as io, subprocess.Popen(
                    [sys.executable, "-c", "import time; time.sleep(3)"],
                    stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE) as p:
                try:
                    session = t10.Session(p, io, [])
                    self.assertGreater(fill_pipe(p.stdin.fileno()), 0)
                    session.mutation_row = {"send_state": "未送信"}
                    start = time.monotonic()
                    with self.assertRaisesRegex(a.Failure, "時間上限"):
                        session.request(saved_request(i), [], 0.12)
                    self.assertLess(time.monotonic() - start, 1.5)
                    self.assertEqual(session.mutation_row["send_state"], "未送信")
                    self.assertIsNone(p.poll())
                finally:
                    p.kill()
                    p.wait(timeout=2)

    def test_short_writes_and_mid_write_events(self):
        for mode in ("benign", "stdout", "stderr", "epipe", "exit"):
            with self.subTest(mode=mode):
                self.exercise(mode)

    def test_stalled_fragments_share_one_deadline(self):
        # 読取りを進めても、最初に決めた期限は延びない。
        code = """
import os, time
os.write(2, b'{"msg":"ready"}' + bytes([10]))
while os.read(0, 1) != b'\\n': pass
for c in b'{"jsonrpc":"2.0"':
    os.write(1, bytes([c]))
    time.sleep(0.025)
time.sleep(2)
"""
        with selectors.DefaultSelector() as io, subprocess.Popen(
                [sys.executable, "-c", code], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE) as p:
            try:
                s = t10.Session(p, io, [])
                self.assertTrue(io.select(3))
                self.assertEqual(s.logs(), [{"msg": "ready"}])
                s.mutation_row = {"send_state": "未送信"}
                start = time.monotonic()
                with self.assertRaisesRegex(a.Failure, "時間上限"):
                    s.request(saved_request(1), [], 0.15)
                self.assertLess(time.monotonic() - start, 0.9)
                self.assertEqual(s.mutation_row["send_state"], "送信済み")
                self.assertGreater(len(s.pending), 0)
            finally:
                p.kill()
                p.wait(timeout=2)

    def test_extra_frames_in_one_reply(self):
        for suffix in (b"{}", encode_result(2, {})):
            reply = encode_result(1, {}) + suffix
            code = "import os,sys; sys.stdin.buffer.readline(); os.write(1," + repr(reply) + "); os.read(0,1)"
            with self.subTest(suffix=suffix), selectors.DefaultSelector() as io, subprocess.Popen(
                    [sys.executable, "-c", code], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE) as p:
                try:
                    with self.assertRaisesRegex(a.Failure, "応答フレーム"):
                        t10.Session(p, io, []).request(a.INIT, [], 2)
                finally:
                    p.kill()
                    p.wait(timeout=2)

    def test_log_collection_notification_and_eof_boundaries(self):
        for action in ("logs", "notification", "finish"):
            with self.subTest(action=action), selectors.DefaultSelector() as io, subprocess.Popen(
                    [sys.executable, "-c", "import os; os.write(1,b'x'); os.read(0,4096)"],
                    stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE) as p:
                try:
                    session = t10.Session(p, io, [])
                    self.assertTrue(io.select(2))
                    with self.assertRaisesRegex(a.Failure, "余分なstdout"):
                        if action == "notification":
                            session.send(b.request("notifications/initialized"), time.monotonic() + 1)
                        else:
                            getattr(session, action)()
                finally:
                    p.kill()
                    p.wait(timeout=2)


if __name__ == "__main__":
    if sys.argv[1:2] == ["peer"]:
        peer(sys.argv[2], Path(sys.argv[3]), int(sys.argv[4]), int(sys.argv[5]))
    else:
        unittest.main()
