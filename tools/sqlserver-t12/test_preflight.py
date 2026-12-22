"""T12の公開スキーマと送信境界を別プロセスのMCP受信履歴で確認する。"""
import contextlib
import io
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import offline as o


def published_tools(schemas):
    tools = [{"name": name, "inputSchema": schema} for name, schema in schemas.items()]
    for tool in tools:
        if tool["name"] == "via_api":
            row = {"type": "object", "required": ["id", "label"], "additionalProperties": False,
                   "properties": {"id": {"type": "integer"}, "label": {"type": "string"}}}
            tool["outputSchema"] = {"type": "object", "required": ["rows"], "additionalProperties": False,
                                    "properties": {"rows": {"type": "array", "items": row}}}
    return {"tools": tools}


def serve_peer(directory):
    listing = json.loads((directory / "listing.json").read_text())
    with (directory / "received").open("w", buffering=1) as history:
        for line in sys.stdin:
            message = json.loads(line)
            method = message["method"]
            print(json.dumps([method, message.get("id")]), file=history, flush=True)
            if method == "initialize":
                print(json.dumps({"msg": "start", "binary_version": "sqlserver-test-efb9386",
                                  "go_version": "go1.27.4"}), file=sys.stderr, flush=True)
                result = {"protocolVersion": "2025-11-25", "capabilities": {"tools": {}},
                          "serverInfo": {"name": "t12", "version": "sqlserver-test-efb9386"}}
            elif method == "notifications/initialized":
                continue
            elif method == "tools/list":
                result = listing
            elif method == "tools/call":
                # スキーマの制約に反した要求でも成功シナリオの応答を返す模擬製品。
                params = message["params"]
                if params["name"] == "rollback":
                    for mark in ("t12-first-one", "t12-child-duplicate", "t12-parent-caught"):
                        print(json.dumps({"msg": "script_console", "message": mark}), file=sys.stderr, flush=True)
                    result = {"isError": True, "content": [{"type": "text", "text": "Tool execution failed"}]}
                else:
                    ids = params["arguments"]["ids"]
                    rows = [{"id": n, "label": text} for n, text in [(1, "日本語"), (2, "O'Brien")] if n in ids]
                    body = {"rows": rows if rows or params["name"] == "via_api" else None}
                    result = {"structuredContent": body, "content": [{"type": "text", "text": json.dumps(body)}]}
            else:
                raise ValueError("未対応の模擬要求")
            print(json.dumps({"jsonrpc": "2.0", "id": message["id"], "result": result}), flush=True)
    print(json.dumps({"msg": "mcp_stdio_stopped"}), file=sys.stderr, flush=True)


def simulated_run(schemas):
    popen = subprocess.Popen
    with tempfile.TemporaryDirectory() as tmp:
        directory = Path(tmp)
        (directory / "listing.json").write_text(json.dumps(published_tools(schemas)))

        def launch(command, **options):
            if command[0] != str(o.b.ROOT / o.a.BINARY):
                raise AssertionError("予期しない子プロセス")
            return popen([sys.executable, "-EsB", __file__, "--peer", tmp], **options)

        with patch.object(o.sys, "argv", ["offline.py", "offline"]), \
                patch.object(o.platform, "system", return_value="Darwin"), \
                patch.object(o.platform, "machine", return_value="arm64"), \
                patch.object(o, "verify", return_value={}), patch.object(o.tempfile, "tempdir", tmp), \
                patch.object(o.subprocess, "Popen", side_effect=launch), contextlib.redirect_stdout(io.StringIO()):
            code = o.run()
        path, = directory.glob("t12-offline-*/result.json")
        history = [json.loads(line) for line in (directory / "received").read_text().splitlines()]
        return code, json.loads(path.read_text()), history


def schemas():
    return json.loads((o.HERE / "input_schemas.json").read_text())


def review_cases():
    for name, key, value in (("via_api", "maxItems", 1), ("via_sql", "minItems", 1),
                             ("rollback", "required", ["nyan_mode"])):
        inputs = schemas()
        target = inputs[name] if name == "rollback" else inputs[name]["properties"]["ids"]
        target[key] = value
        yield key, inputs


class Preflight(unittest.TestCase):
    def assert_stopped_before_calls(self, outcome):
        code, report, history = outcome
        self.assertEqual(code, 1)
        self.assertEqual(report["status"], "FAIL")
        self.assertFalse(report.get("schemas_match"))
        self.assertEqual(report.get("validated_requests", 0), 0)
        self.assertEqual(report.get("observations", 0), 0)
        self.assertEqual(report["runs"], [])
        self.assertEqual(history, [["initialize", 1], ["notifications/initialized", None], ["tools/list", 2]])
        self.assertTrue(report["reaped"] and report["fixtures_removed"])
        self.assertEqual(report["cleanup"], "確認済み")
        return report["reason"]

    def test_constraints_stop_before_first_call(self):
        for key, inputs in review_cases():
            with self.subTest(key=key):
                reason = self.assert_stopped_before_calls(simulated_run(inputs))
                self.assertEqual(reason, "公開入力スキーマ不一致")

    def test_invalid_or_unverifiable_schemas(self):
        for name, path, value in (
            ("via_api", ("required",), "ids"),
            ("via_api", ("properties",), []),
            ("via_api", ("properties", "ids", "type"), "string"),
            ("via_api", ("properties", "ids", "items"), {"type": "boolean"}),
            ("via_api", ("properties", "ids", "maxItems"), "1"),
            ("via_api", ("additionalProperties",), 0),
            ("via_sql", ("properties", "ids", "examples"), [[True]]),
            ("via_sql", ("properties", "ids", "uniqueItems"), True),
            ("rollback", ("allOf",), [{"minProperties": 1}]),
            ("rollback", ("$ref",), "#/$defs/missing"),
        ):
            with self.subTest(name=name, path=path):
                inputs = schemas()
                target = inputs[name]
                for key in path[:-1]:
                    target = target[key]
                target[path[-1]] = value
                reason = self.assert_stopped_before_calls(simulated_run(inputs))
                self.assertEqual(reason, "公開入力スキーマ不一致")

    def test_invalid_last_request_blocks_entire_plan(self):
        for args, reason in (
            ([], "予定要求のツール・引数形式"),
            ({}, "予定要求の必須引数"),
            ({"ids": 2}, "予定要求の整数配列"),
            ({"ids": [True]}, "予定要求の整数配列"),
            ({"ids": [1.5]}, "予定要求の整数配列"),
            ({"ids": ["1"]}, "予定要求の整数配列"),
            ({"ids": [], "extra": 1}, "予定要求の追加引数"),
            ({"ids": [], "nyan_mode": "other"}, "予定要求の実行モード"),
        ):
            with self.subTest(args=args):
                plan = list(o.requests())
                tool, _, rows = plan[-1]
                plan[-1] = tool, args, rows
                with patch.object(o, "requests", return_value=iter(plan)) as build:
                    actual = self.assert_stopped_before_calls(simulated_run(schemas()))
                self.assertEqual(actual, reason)
                build.assert_called_once_with()

    def test_permitted_arguments(self):
        inputs = o.listing(published_tools(schemas()))
        plan = list(o.requests())
        plan[0] = "via_api", {"ids": [2.0], "nyan_mode": ""}, None
        plan[3] = "via_sql", {"extra": True, "nyan_mode": "checkOnly"}, None
        plan[6] = "rollback", {"ids": "追加項目"}, None
        o.check_plan(inputs, plan)

    def test_normal_pipe(self):
        code, report, history = simulated_run(schemas())
        self.assertEqual(code, 0)
        self.assertEqual([seq for method, seq in history if method == "tools/call"], list(range(3, 11)))
        self.assertEqual([r["status"] for r in report["runs"]], ["PASS"] * 6 + ["期待失敗", "PASS"])
        self.assertTrue(report["schemas_match"] and report["eof"] and report["reaped"] and report["fixtures_removed"])
        self.assertFalse(report["forced"])
        self.assertEqual((report["validated_requests"], report["observations"], report["exit_code"],
                          report["privacy"], report["cleanup"]), (8, 9, 0, "PASS", "確認済み"))


if __name__ == "__main__" and sys.argv[1:2] == ["--peer"]:
    serve_peer(Path(sys.argv[2]))
