"""更新ログの要求への帰属、SQL識別・順序を実パイプと合成イベントで検査する。"""
import contextlib
import json
import os
import select
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import compare as c
from mutation_peer import event
from plan import Case, SEED, groups
from test_compare import success

WORK = Path("/t13-fixture")


def fixed_events(case):
    events = []
    for file, count in case.counts:
        e = event(WORK, file, "valid")
        e.update(api=case.op, rows_affected=count)
        events.append(e)
    return events + [dict(msg="script_console", message=marker) for marker in case.markers]


def check_log(case, events):
    reply = ({"isError": True, "content": [{"type": "text", "text": "Tool execution failed"}]}
             if case.error else success(case.want))
    return c.verdict(case, reply, events, WORK)


def exercise(op, fault):
    """製品用のPopenだけを模擬子に差替え、run_groupから終了・削除まで通す。"""
    case = next(x for section in dict(groups("sqlite"))["crud-child"] for x in section
                if x.op == op and x.id.endswith("-zero"))
    case.state = dict(SEED)
    if fault == "partial":
        case.args = {**case.args, "padding": "x" * 8192}
    recovery = Case("follow", "direct", "insert_one", {"id": 11, "label": "回復"},
                    {"rowsAffected": 1}, {**SEED, 11: "回復"})
    sections = [[case, recovery]]
    if fault == "between":
        sections[0].insert(0, Case("previous", "direct", "all_rows", {}, c.rows(SEED), SEED))
    record = dict(group="control", sessions=[])
    actual_popen = subprocess.Popen
    actual_send = c.Session.send
    actual_write = os.write
    peer = Path(__file__).with_name("mutation_peer.py").resolve()
    signal_read, signal_write = os.pipe()
    with contextlib.ExitStack() as stack:
        stack.callback(os.close, signal_read)
        stack.callback(os.close, signal_write)
        directory = Path(stack.enter_context(tempfile.TemporaryDirectory()))
        history = directory / "history"
        history.touch()
        listing = directory / "listing"
        listing.write_text(json.dumps({"tools": [dict(name="entry", title="entry", description="", inputSchema=c.SCHEMA)]}))

        def launch(argv, **kwargs):
            return actual_popen([sys.executable, "-B", peer, op, fault, str(signal_read), history, listing],
                                pass_fds=(signal_read,), **kwargs)

        def observer(_, work, db, action, state):
            with contextlib.closing(sqlite3.connect(work / "fixture.db")) as conn:
                if action == "seed":
                    conn.executescript((c.HERE / "seed.sql").read_text())
                result = [dict(id=n, label=v) for n, v in conn.execute("SELECT id,label FROM items ORDER BY id")]
                c.same(result, c.rows(state), "独立接続の確定行")
                return result

        def early(io):
            actual_write(signal_write, b"x")
            if not select.select([io.child.stderr], [], [], 4)[0]:
                raise AssertionError("模擬子との同期失敗")

        def send(io, msg, deadline):
            if msg.get("params", {}).get("arguments", {}).get("op") == op:
                if fault in ("pipe", "buffer", "between"):
                    early(io)
                    if fault == "buffer":
                        # 親が既に復号して保有している場合を、子が実際に書いた1行から作る。
                        io.events.append(c.a.read_json(os.read(io.child.stderr.fileno(), 4096)))
                if fault == "partial":
                    def write(fd, data):
                        written = actual_write(fd, data)
                        if fd == io.child.stdin.fileno() and len(data) == 4096:
                            early(io)
                        return written
                    with mock.patch.object(os, "write", write):
                        return actual_send(io, msg, deadline)
            return actual_send(io, msg, deadline)

        stack.enter_context(mock.patch.object(c.subprocess, "Popen", launch))
        stack.enter_context(mock.patch.object(c, "observe", observer))
        stack.enter_context(mock.patch.object(c.Session, "send", send))
        c.run_group(peer, None, "sqlite", "test", sections, record)
        if "first_failure" not in record:
            c.results(record, sections)
        return record, history.read_text().splitlines()


class MutationLog(unittest.TestCase):
    def test_request_boundaries(self):
        for op in ("update_one", "delete_one"):
            for fault in ("valid", "pipe", "buffer", "api", "directory", "extension", "missing", "level",
                          "partial", "between", "init", "list", "eof"):
                with self.subTest(op=op, fault=fault):
                    record, history = exercise(op, fault)
                    item, = record["sessions"]
                    self.assertTrue(record["removed"] and item["reaped"])
                    steps = item["cases"]
                    if fault == "valid":
                        self.assertNotIn("first_failure", record)
                        self.assertTrue(item["eof"] and not item["forced"])
                        self.assertEqual(history, [op, "insert_one"])
                    elif fault in ("init", "list", "eof"):
                        self.assertEqual(record["first_failure"], "更新完了ログの帰属不明")
                        self.assertEqual(history, [op, "insert_one"] if fault == "eof" else [])
                    elif fault in ("pipe", "buffer", "partial", "between"):
                        self.assertEqual(record["first_failure"], "更新完了ログの帰属不明")
                        self.assertEqual(history, ["all_rows"] if fault == "between" else [])
                        self.assertEqual(len(steps), 2 if fault == "between" else 1)
                        step = steps[-1]
                        self.assertFalse(step["received"])
                        self.assertEqual(step["send_state"], "不明" if fault == "partial" else "未送信")
                    else:
                        self.assertEqual(record["first_failure"], "SQL実行順・件数")
                        self.assertEqual(history, [op])
                        step, = steps
                        self.assertTrue(step["received"])
                        self.assertEqual(step["send_state"], "送信済み")

    def test_fixed_mutations(self):
        checked = 0
        for db in ("sqlite", "duckdb"):
            for sections in dict(groups(db)).values():
                for section in sections:
                    for case in section:
                        if not case.counts:
                            continue
                        events = fixed_events(case)
                        observed = check_log(case, events)
                        self.assertEqual(observed["api_mutations"], [
                            {"api": case.op, "file": name + ".sql", "rows_affected": count}
                            for name, count in case.counts])
                        for i in range(len(case.counts)):
                            checked += 1
                            changes = [("api", "wrong"), ("file", "/other/" + Path(events[i]["file"]).name),
                                       ("level", "INFO"), ("rows_affected", bool(case.counts[i][1])),
                                       ("rows_affected", float(case.counts[i][1])), ("rows_affected", str(case.counts[i][1]))]
                            for key, value in changes:
                                with self.subTest(db=db, case=case.id, i=i, key=key, value=value):
                                    altered = list(events)
                                    altered[i] = {**events[i], key: value}
                                    with self.assertRaisesRegex(c.a.Failure, "SQL実行順・件数"):
                                        check_log(case, altered)
                        if case.op == "pair" and case.error:
                            false_success = {**events[0], "file": str(WORK / "second.sql")}
                            with self.assertRaisesRegex(c.a.Failure, "SQL実行順・件数"):
                                check_log(case, [events[0], false_success, *events[1:]])
        self.assertEqual(checked, 18)
