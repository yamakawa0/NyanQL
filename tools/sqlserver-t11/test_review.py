"""T11-01・02。実行器の保存結果と、OSパイプの相手側で記録した受信履歴を照合する。"""
import contextlib
import json
import os
import shutil
import socket
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import t11
from t10stdio import Session as BaseSession

TARGETS = {route + case: pos + offset for route, offset in (("a", 0), ("b", 26))
           for case, pos in (("C03", 23), ("D03", 27), ("D05", 30), ("D07", 33))}
EARLY = "原因ログの先行受信"


def exercise(faults):
    suite = t11.cases(False)
    samples = {c.id: {"rows": c.rows, "reject": c.reject} for c in suite}
    popen, session_class = subprocess.Popen, t11.Session
    states = []
    with tempfile.TemporaryDirectory() as directory, contextlib.ExitStack() as stack:
        folder = Path(directory)
        plan, history, dest = (folder / n for n in ("plan", "history", "result.json"))
        plan.write_text(json.dumps({"faults": faults, "samples": samples}))
        history.touch()
        active = None

        def start(cmd, **kwargs):
            nonlocal active
            active, child_side = socket.socketpair()
            stack.callback(active.close)
            active.settimeout(5)
            with child_side:
                fd = child_side.fileno()
                return popen([shutil.which("node"), t11.HERE / "review_peer.js", plan, history, str(fd)],
                             pass_fds=(fd,), **kwargs)

        def inject(kind, marker):
            active.sendall(json.dumps(dict(kind=kind, marker=marker)).encode() + b"\n")
            if active.recv(1) != b"!":
                raise AssertionError("模擬製品のstderr出力未確認")

        class TimedSession(session_class):
            fragment = False
            early_marker = None

            def log_bytes(self, chunk):
                if self.fragment and not chunk.endswith(b"\n"):
                    inject("finish", "")
                    self.fragment = False
                start = len(self.events)
                try:
                    return super().log_bytes(chunk)
                finally:
                    if self.early_marker and any(e.get("message") == self.early_marker for e in self.events[start:]):
                        states.append(self.mutation_row["send_state"])

            def send(self, message, deadline):
                row = self.mutation_row
                fault = faults.get(row["route"] + row["case"]) if row and row["profile"] == "boundary" else None
                if fault not in ("early", "partial", "fragment", "buffered"):
                    return super().send(message, deadline)
                marker = f"t11-{row['route']}-q_{row['case'].lower()}-{samples[row['case']]['reject']}"
                self.early_marker = marker
                if fault == "partial":
                    original_write = os.write
                    def short_write(fd, data):
                        size = original_write(fd, data[:5])
                        inject("partial", marker)
                        return size
                    with patch.object(os, "write", short_write):
                        return super().send(message, deadline)
                self.fragment = fault == "fragment"
                inject(fault, marker)
                if fault == "buffered":
                    # stderrの行が親のイベント列に既に残っている状態を作る。
                    BaseSession.log_bytes(self, os.read(self.child.stderr.fileno(), 16384))
                    states.append(row["send_state"])
                return super().send(message, deadline)

        with patch.object(subprocess, "Popen", start), patch.object(t11, "Session", TimedSession):
            code = t11.execute(False, None, dest, {})
        return code, json.loads(dest.read_bytes()), [int(x) for x in history.read_text().splitlines()], states


class Review(unittest.TestCase):
    def assert_stop(self, output, key, reason, state="送信済み"):
        code, report, history, _ = output
        position = TARGETS[key]
        self.assertEqual((code, report["status"], len(report["runs"])), (1, "FAIL", position))
        last = report["runs"][-1]
        self.assertEqual((last["route"] + last["case"], last["send_state"], last["status"]), (key, state, "FAIL"))
        self.assertEqual((report["reason"], last["first_failure"]), (reason, reason))
        self.assertEqual(last["response_received"], state == "送信済み")
        # 子は受信した要求のIDを応答前に記録する。停止後の回復・後続・再送も検出する。
        count = position if state == "送信済み" else position - 1
        self.assertEqual(history, list(range(4, count + 4)))
        self.assertTrue(all(p["reaped"] for p in report["profiles"]))
        self.assertTrue(report["fixtures_removed"])
        self.assertEqual(report["cleanup"], "確認済み")
        self.assertNotEqual(report["privacy"], "PASS")
        return last

    def test_normal_and_unrelated_error(self):
        code, report, history, _ = exercise({})
        self.assertEqual(code, 0)
        self.assertEqual(history, list(range(4,64)))
        self.assertEqual(sum(r["status"] == "期待拒否" for r in report["runs"]), 8)
        self.assertEqual((report["privacy"], report["cleanup"]), ("PASS", "確認済み"))
        last = self.assert_stop(exercise({"aC03": "missing"}), "aC03", "上限拒否原因未確認")
        self.assertFalse(last["cause_match"])

    def test_preexisting_stderr_all_targets(self):
        for key in TARGETS:
            with self.subTest(key=key):
                out = exercise({key: "early"})
                self.assertEqual(out[3], ["未送信"])
                self.assert_stop(out, key, EARLY, "未送信")
        out = exercise(dict.fromkeys(TARGETS, "early"))
        self.assert_stop(out, "aC03", EARLY, "未送信")
        self.assertEqual(out[3], ["未送信"])

    def test_buffer_fragment_and_partial_send(self):
        for fault, state in (("buffered", "未送信"), ("fragment", "未送信"), ("partial", "不明")):
            with self.subTest(fault=fault):
                out = exercise({"aC03": fault})
                self.assert_stop(out, "aC03", EARLY, state)
                self.assertEqual(out[3], [state])

    def test_short_rows_and_columns(self):
        sizes = {"C03": (3,25), "D03": (1,1024), "D05": (1,1024), "D07": (2,1024)}
        for key in TARGETS:
            case = key[1:]
            kind = "行数不足" if case == "C03" else "内容切詰め"
            with self.subTest(key=key):
                row = self.assert_stop(exercise({key:"short"}), key, "上限拒否時の" + kind)
                self.assertEqual((row["row_class"], row["partial_response"]), (kind, True))
                self.assertEqual((row["observed_rows"], row["response_json_bytes"]), sizes[case])
                if case == "D05":
                    self.assertEqual(row["decoded_length"], 759)

    def test_full_empty_null_and_mismatch(self):
        for route in ("a", "b"):
            key = route + "C03"
            for fault, kind, partial in (("full","全行・全内容返却",False), ("empty","空配列返却",False),
                                         ("null","null返却",False), ("wrong","値・型不一致",None)):
                with self.subTest(key=key, fault=fault):
                    row = self.assert_stop(exercise({key:fault}), key, "上限拒否時の" + kind)
                    self.assertEqual(row["row_class"], kind)
                    self.assertIs(row["partial_response"], partial)

    def test_error_shapes_and_invalid_json(self):
        for route in ("a", "b"):
            key = route + "C03"
            for fault, reason in (("mixed","固定エラーへの構造化データ混入"), ("extra","固定エラーへの余分な項目"),
                                  ("block_extra","固定エラーへの余分な項目"), ("foreign","不正なMCPエラー形式"),
                                  ("malformed","不正なMCPエラー形式"), ("broken","invalid JSON"),
                                  ("discordant","MCP両表現の不一致")):
                with self.subTest(key=key, fault=fault):
                    row = self.assert_stop(exercise({key:fault}), key, reason)
                    self.assertEqual(row["response_class"], "JSON解析失敗" if fault == "broken" else reason)
                    self.assertIs(row["partial_response"], True if fault == "mixed" else None)
                    if fault == "mixed":
                        self.assertEqual((row["row_class"], row["observed_rows"]), ("行数不足", 3))

    def test_uncertain_values_and_noncanonical_base64(self):
        from diagnostics import describe_body
        suite = {c.id: c for c in t11.cases(False)}
        for key, body, kind in (
            ("C03", {}, "判定不能"), ("C03", {"value":True}, "値・型不一致"),
            ("C03", {"value":[{"n":True}]}, "行数不足"),
            ("D05", {"value":[{"bin":"/x=="}]}, "値・型不一致"),
            ("D05", {"value":[{"bin":"AA=="}]}, "値・型不一致"),
            ("D03", {"value":[{"pad":"a"}]}, "値・型不一致"),
            ("D03", {"value":[{"bin":"xxxx", "pad":"a"*999}]}, "値・型不一致"),
        ):
            row = {}
            self.assertEqual(describe_body(body, "b", suite[key].rows, row), kind)
            self.assertIsNone(row["partial_response"])

    def test_private_fields_in_malformed_error(self):
        case = next(c for c in t11.cases(False) if c.id == "C03")
        marker = "t11-review-private"
        for extra in ({"structuredContent":{"value":[{"n":marker}]}}, {"unexpected":marker},
                      {"content":[dict(t11.t05.ERROR["content"][0], other=marker)]},
                      {"structuredContent":{"value":'{"n":"\\u007411-review-private"}'}}):
            row = {}
            with self.assertRaisesRegex(t11.a.Failure, "^privacy$"):
                t11.check_response(dict(t11.t05.ERROR, **extra), [], case, "b", "rows", [marker], row)
            self.assertNotIn(marker, json.dumps(row))
