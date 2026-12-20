"""実際のcases.jsと実行器を通し、1要求の原因だけを差し替えるオフライン回帰。"""
import contextlib
import functools
import io
import json
from pathlib import Path
import shlex
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import t07 as t


@functools.lru_cache(maxsize=1)
def sqlite_node():
    bundled = Path.home() / ".cache/codex-runtimes/codex-primary-runtime/dependencies/node/bin/node"
    for node in (shutil.which("node"), bundled):
        if node and Path(node).is_file() and subprocess.run(
                [node, "--no-warnings", "-e", "require('node:sqlite')"], capture_output=True).returncode == 0:
            return str(node)
    raise RuntimeError("合成製品の実行にはnode:sqliteを含むNode.jsが必要")


def simulate(target, fault, dialect="sqlserver"):
    with tempfile.TemporaryDirectory() as tmp:
        root = Path(tmp)
        trace = root / "trace"
        exe = root / "peer"
        command = [sqlite_node(), "--no-warnings", str(t.HERE / "cause_peer.js"), target, fault, dialect, str(trace)]
        exe.write_text("#!/bin/sh\nexec " + shlex.join(command) + ' "$@"\n')
        exe.chmod(0o700)
        mkdir = tempfile.mkdtemp

        def make_dir(*args, **kwargs):
            if kwargs.get("prefix") == "t07-offline-":
                kwargs["dir"] = tmp
            return mkdir(*args, **kwargs)

        fixtures = t.fixtures
        sequence = t.sequence

        def synthetic_fixtures(work, token, live):
            assert not live
            tools = fixtures(work, token, False)
            if dialect == "sqlserver":
                # 接続設定・観測器はSQLiteのまま、JSだけ実DB用の固定資材で照合する。
                shutil.copyfile(t.HERE / "cases.js", work / "cases.js")
            return tools

        def synthetic_sequence(session, obs, work, markers, report, runtime_dialect):
            assert runtime_dialect == "sqlite" and report["mode"] == "offline"
            return sequence(session, obs, work, markers, report, dialect)

        terminal = io.StringIO()
        with patch.object(t, "fixtures", side_effect=synthetic_fixtures), patch.object(t, "sequence", synthetic_sequence), \
             patch.object(t, "verify", return_value={}), patch.object(t.a, "BINARY", str(exe)), \
             patch.object(t.tempfile, "mkdtemp", side_effect=make_dir), \
             patch.object(t.platform, "system", return_value="Darwin"), patch.object(t.platform, "machine", return_value="arm64"), \
             contextlib.redirect_stdout(terminal):
            rc = t.run("offline")
        record = next(root.glob("t07-offline-*/result.json")).read_text()
        assert "t07-private-sample" not in record + terminal.getvalue()
        entries = [json.loads(line) for line in trace.read_text().splitlines()]
        requests = [item["request"] for item in entries if "request" in item]
        expected = []
        for name in requests:
            expected.extend([{"request": name}, {"attempt": "first"}])
            if (name, fault) != (target, "first"):
                expected.append({"attempt": "second"})
        assert entries == expected, "要求・SQL呼出しの重複、欠落または未許可ログ"
        return rc, json.loads(record), requests


def review_matrix():
    for route in ("b", "c"):
        for step in ("not_null", "duplicate", "caught"):
            faults = ["deadlock", "swapped", "statement-end", "unnumbered"]
            if route == "c":
                faults.append("missing-file")
            for fault in faults:
                yield route + "/" + step, fault


class CauseRegression(unittest.TestCase):
    def test_positive(self):
        for dialect in ("sqlserver", "sqlite"):
            with self.subTest(dialect=dialect):
                rc, r, sent = simulate("-", "-", dialect)
                self.assertEqual((rc, r["status"], len(sent)), (0, "completed", 14))
                self.assertEqual(sum(row["pre"]["matches_before"] + row["post"]["matches_after"] for row in r["runs"]), 28)
                self.assertEqual(r["runs"][-1]["post"]["row_count"], 16)
                self.assertEqual(sum(row.get("cause_match", False) for row in r["runs"]), 6)
                self.assertEqual((r["cleanup"], r["privacy"], r["eof"], r["reaped"]), ("確認済み", "PASS", True, True))

    def assert_stops(self, target, fault, dialect="sqlserver"):
        rc, r, sent = simulate(target, fault, dialect)
        steps = [route + "/" + case["step"] for route, case, _, _ in t.plan()]
        self.assertEqual(sent, steps[:steps.index(target) + 1])
        self.assertEqual([row["id"] for row in r["runs"]], sent)
        row = r["runs"][-1]
        self.assertEqual((rc, r["status"], r["phase"]), (1, "FAIL", target))
        self.assertEqual(row["first_failure"], r["reason"])
        reason = "SQL進捗の不一致" if (target, fault) == ("b/caught", "first") else "期待する制約違反を確認できない"
        self.assertEqual(r["reason"], reason)
        self.assertFalse(row["cause_match"])
        self.assertTrue(row["response_received"] and row["response_match"])
        self.assertEqual(row["send_state"], "送信済み")
        self.assertTrue(row["after_product_stop"]["matches_before"])
        self.assertTrue(r["forced"] and r["reaped"] and r["fixtures_removed"])
        self.assertEqual(r["cleanup"], "確認済み")

    def test_review_matrix(self):
        for target, fault in review_matrix():
            with self.subTest(target=target, fault=fault):
                self.assert_stops(target, fault)

    def test_non_constraint_failures(self):
        for route in ("b", "c"):
            for fault in ("conversion", "first", "digits", "business", "timeout", "cancel", "connection", "private", "wrong-route"):
                with self.subTest(route=route, fault=fault):
                    self.assert_stops(route + "/caught", fault)

    def test_dialect_and_owned_column(self):
        for route in ("b", "c"):
            for step in ("not_null", "duplicate"):
                for dialect, fault in (("sqlserver", "other-dialect"), ("sqlite", "other-dialect"),
                                       ("sqlite", "other-table"), ("sqlite", "other-column")):
                    with self.subTest(route=route, step=step, dialect=dialect, fault=fault):
                        self.assert_stops(route + "/" + step, fault, dialect)


if __name__ == "__main__":
    unittest.main()
