"""合成MCP応答とローカル子プロセスだけでT04の停止・回復・非記録を検査する。"""

from contextlib import ExitStack, redirect_stderr, redirect_stdout
import io
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch

import t04 as t


def cases():
    return json.loads((t.HERE / "expected.json").read_text())


def success(body):
    return {"content": [{"type": "text", "text": json.dumps(body)}], "structuredContent": body}


def error():
    return {"isError": True, "content": [{"type": "text", "text": "Tool execution failed"}]}


def mock_child(scenario):
    oracle = {c["id"]: c for c in cases()}
    for line in sys.stdin.buffer:
        req = json.loads(line)
        method = req["method"]
        if method == "notifications/initialized":
            continue
        if method == "initialize":
            result = {"serverInfo": {"name": "t04", "version": t.a.VERSION},
                      "protocolVersion": t.output.PROTOCOL, "capabilities": {"tools": {}}}
        elif method == "tools/list":
            result = {"tools": [{"name": name, "inputSchema": {"type": "object"}} for name in (t.TOOL, t.t03.IDENTITY)]}
        elif req["params"]["name"] == t.t03.IDENTITY:
            row = dict(t.output.REFERENCE, db_name=t.b.DB, login_name=t.t03.LOGIN, session_id=1, can_view_connections=0)
            if scenario == "target":
                row["db_name"] = "other"
            result = success({"rows": [row], "encryption": None})
        else:
            case = oracle[req["params"]["arguments"]["case_id"]]
            result = success({"success": True, "status": 200, "result": case["rows"]})
            if "live_limit" in case:
                result = error()
            if case["id"] == "08-over-array":
                if scenario == "schema":
                    result["content"][0]["text"] = "Tool arguments did not match the input schema"
                if scenario == "id":
                    req["id"] += 1
                if scenario == "timeout":
                    time.sleep(8)
                if scenario == "early":
                    return 7
            if case["id"] == "08-recover-array":
                if scenario == "recovery":
                    result = error()
                if scenario == "privacy":
                    result = success({"private": os.environ[t.b.PASSWORD]})
        print(json.dumps({"jsonrpc": "2.0", "id": req["id"], "result": result}), flush=True)
    for event in ("starting", "config_loaded", "api_config_loaded", "mcp_stdio_starting", "mcp_stdio_stopped"):
        print(json.dumps({"msg": event, "binary_version": t.a.VERSION, "go_version": "go1.27.4"}), file=sys.stderr)
    return 4 if scenario == "exit" else 0


class Validator(unittest.TestCase):
    def test_limit_contract(self):
        case = next(c for c in cases() if "live_limit" in c)
        row = {}
        t.check_case(error(), case, "live", row)
        self.assertEqual(row["cause"], "配布候補単独では未確定")
        for bad in ({"isError": 1}, {"isError": False}, {"structuredContent": {}}, {"_meta": {}},
                    {"content": []}, {"content": [{"type": "text", "text": "invalid SQL"}]}):
            with self.subTest(bad=bad), self.assertRaises(t.a.Failure):
                t.check_case(error() | bad, case, "live", {})
        with self.assertRaises(t.a.Failure):
            t.check_case(success({"success": True, "status": 200, "result": []}), case, "live", {})
        with self.assertRaises(t.a.Failure):
            t.check_case(error(), case, "offline", {})

    def test_rows_and_representations(self):
        want = {"rows": [{"n": 0, "v": None}, {"n": 1, "v": ""}]}
        rows = want["rows"]
        for bad in ([{"n": False, "v": None}, rows[1]], [rows[0], {"n": True, "v": ""}],
                    rows[::-1], rows[:1], [rows[0], {"n": 1, "v": None}], [{"x": 0}, rows[1]],
                    [{"n": 2, "v": None}, rows[1]], {}, None, ""):
            with self.subTest(bad=bad), self.assertRaises(t.a.Failure):
                t.check_case(success({"success": True, "status": 200, "result": bad}), want, "live", {})
        for bad in (None, "", {}, False):
            with self.assertRaises(t.a.Failure):
                t.check_case(success({"success": True, "status": 200, "result": bad}), {"rows": []}, "live", {})
        result = success({"success": True, "status": 200, "result": rows})
        result["content"][0]["text"] = "{}"
        with self.assertRaises(t.a.Failure):
            t.check_case(result, want, "offline", {})


class Lifecycle(unittest.TestCase):
    def simulate(self, scenario, root):
        secret = secrets.token_urlsafe(32) + '"日本'
        terminal = io.StringIO()
        original = subprocess.Popen
        work = []
        def start(cmd, **kwargs):
            work.append(Path(kwargs["cwd"]))
            self.assertTrue(kwargs["env"][t.b.PASSWORD] == secret)
            self.assertTrue(all(secret not in arg for arg in cmd))
            for p in work[0].rglob("*"):
                if p.is_file():
                    t.a.inspect_private(p.read_bytes(), [secret])
            return original([sys.executable, "-E", "-s", "-B", __file__, "--mock-child", scenario], **kwargs)
        before = set(root.iterdir())
        with ExitStack() as ctx:
            for cm in (redirect_stdout(terminal), redirect_stderr(terminal), patch.object(t, "verify", return_value={}),
                       patch.object(t.platform, "system", return_value="Darwin"),
                       patch.object(t.platform, "machine", return_value="arm64"),
                       patch.object(sys.stdin, "isatty", return_value=True), patch.object(terminal, "isatty", return_value=True),
                       patch.object(t.ssl.SSLContext, "load_verify_locations"), patch.object(t.b, "read_password", return_value=secret),
                       patch.object(t.subprocess, "Popen", start)):
                ctx.enter_context(cm)
            code = t.run("live", root, root, timeout=1 if scenario == "timeout" else 5)
        created = set(root.iterdir()) - before
        self.assertEqual(len(created), 1)
        raw = (created.pop() / "result.json").read_bytes()
        t.a.inspect_private(raw, [secret])
        t.a.inspect_private(terminal.getvalue(), [secret])
        r = json.loads(raw)
        self.assertEqual(code, 0 if scenario == "ok" else 1)
        self.assertTrue(r["fixtures_removed"] and r["reaped"] and not work[0].exists())
        with self.assertRaises(ProcessLookupError):
            os.kill(r["pid"], 0)
        return r

    def test_recover_and_preserve(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            r = self.simulate("ok", root)
            self.assertTrue(r["eof_stop"] and r["privacy"] == "PASS" and not r["forced"])
            self.assertEqual([row["id"] for row in r["runs"]], [t.t03.IDENTITY, *(c["id"] for c in cases())])
            for i, row in enumerate(r["runs"]):
                if row["id"].startswith("08-over-"):
                    self.assertEqual(row["status"], "共通エラー応答一致")
                    self.assertEqual(r["runs"][i+1]["status"], "PASS")
            first = next(root.glob("*/result.json"))
            data = first.read_bytes()
            failed = self.simulate("recovery", root)
            self.assertEqual(failed["phase"], "08-recover-array")
            self.assertEqual(first.read_bytes(), data)

    def test_unexpected_failures_stop(self):
        for scenario, phase in (("target", t.t03.IDENTITY), ("timeout", "08-over-array"), ("early", "08-over-array"),
                                ("schema", "08-over-array"), ("id", "08-over-array"), ("privacy", "08-recover-array"),
                                ("exit", "EOF・ログ照合")):
            with self.subTest(scenario=scenario), tempfile.TemporaryDirectory() as tmp:
                r = self.simulate(scenario, Path(tmp))
                self.assertEqual(r["phase"], phase)
                self.assertEqual(r["status"], "FAIL")
                if phase != "EOF・ログ照合":
                    self.assertEqual(r["runs"][-1]["id"], phase)
                    self.assertEqual(r["runs"][-1]["status"], "FAIL")
                if scenario == "timeout":
                    self.assertTrue(r["forced"])
                if scenario == "privacy":
                    self.assertEqual(r["reason"], "privacy")


if __name__ == "__main__":
    if sys.argv[1:2] == ["--mock-child"]:
        sys.exit(mock_child(sys.argv[2]))
    unittest.main()
