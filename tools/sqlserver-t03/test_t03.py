"""T03の固定期待値・試験制御を検証する。模擬子はstdioだけを使う。"""

from contextlib import redirect_stderr, redirect_stdout
import io
import json
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch

import t03 as t


def expected():
    return json.loads((t.HERE / "expected.json").read_text())


def sql_body(rows):
    return {"success": True, "status": 200, "result": rows}


def mock_child(scenario):
    # プロトコル試験の合成応答。SQLの意味は別途、配布候補と一時DuckDBで検証する。
    oracle = expected()
    identity = {"rows": [{"db_name": t.b.DB, "login_name": t.LOGIN, **t.b_output.REFERENCE,
                          "session_id": 11, "can_view_connections": 0}], "encryption": None}
    tools = [t.IDENTITY, *t.CASES[:-1], t.CONTROL, t.CASES[-1]]
    for line in sys.stdin.buffer:
        message = json.loads(line)
        method = message["method"]
        if method == "notifications/initialized":
            continue
        if method == "initialize":
            result = {"serverInfo": {"version": t.a.VERSION, "name": "t03"},
                      "capabilities": {"tools": {}}, "protocolVersion": t.b_output.PROTOCOL}
        elif method == "tools/list":
            result = {"tools": [{"name": name} for name in tools]}
        else:
            name = message["params"]["name"]
            if name == t.IDENTITY:
                if scenario == "wrong_target":
                    identity["rows"][0]["login_name"] = "other"
                body = identity
            else:
                body = sql_body(oracle[name])
                if name == "t03_02":
                    if scenario == "no_reply":
                        return 7
                    if scenario == "timeout":
                        time.sleep(8)
                    if scenario == "invalid_json":
                        print("{", flush=True)
                        continue
                    if scenario == "id":
                        message["id"] += 1
                    if scenario == "sql_error":
                        result = {"isError": True, "content": []}
                        print(json.dumps({"jsonrpc": "2.0", "id": message["id"], "result": result}), flush=True)
                        continue
                    if scenario == "leak_reply":
                        body["result"] = [{"nested": json.dumps({"value": os.environ[t.b.PASSWORD]})}]
            result = {"structuredContent": body, "content": [{"type": "text", "text": json.dumps(body)}]}
        print(json.dumps({"jsonrpc": "2.0", "id": message["id"], "result": result}), flush=True)

    for msg in ("starting", "config_loaded", "api_config_loaded", "mcp_stdio_starting", "mcp_stdio_stopped"):
        event = {"msg": msg, "binary_version": t.a.VERSION, "go_version": "go1.27.4"}
        if scenario == "leak_log":
            event["detail"] = os.environ[t.b.PASSWORD]
        print(json.dumps(event), file=sys.stderr, flush=True)
    return 9 if scenario == "exit" else 0


class Checks(unittest.TestCase):
    def test_fixed_rows(self):
        for rows in expected().values():
            with self.subTest(count=len(rows)):
                row = {}
                t.check_result(sql_body(rows), rows, row)
                self.assertEqual(row["actual_count"], len(rows))

    def test_invalid_results(self):
        rows = expected()["t03_01"]
        first, *rest = rows
        for bad, reason in (
            ([{"id": 1}, *rest], "列名"), ([{**first, "unexpected": None}, *rest], "列名"),
            ([{**first, "customer_id": 9}, *rest], "値"), ([{**first, "customer_id": True}, *rest], "JSON型"),
            ([{**first, "customer_name": 1}, *rest], "JSON型"), ([{**first, "note_code": ""}, *rest], "JSON型"),
            (rest, "行数"), (rows[::-1], "行順序"),
        ):
            with self.subTest(reason=reason), self.assertRaisesRegex(t.a.Failure, "^" + reason + "$"):
                t.check_result(sql_body(bad), rows, {})
        for bad in (None, {}, "[ ]", False, [None]):
            with self.assertRaises(t.a.Failure):
                t.check_result(sql_body(bad), [], {})
        for bad in ({}, [], {"success": 1, "status": 200, "result": []}, sql_body([]) | {"status": "200"}):
            with self.assertRaises(t.a.Failure):
                t.check_result(bad, [], {})

    def test_asset_verification(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            for name in [*t.ASSETS, "sqlserver-t03/assets.sha256"]:
                dest = base / name
                dest.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(t.HERE.parent / name, dest)
            with patch.object(t, "HERE", base / "sqlserver-t03"), patch.object(t.b, "verify", return_value={}):
                t.verify(base)
                with (t.HERE / "sql/t03_06.sql").open("a") as sql:
                    sql.write("\n")
                with self.assertRaisesRegex(t.a.Failure, "資材SHA-256"):
                    t.verify(base)

    def test_dialect_and_route(self):
        for mode in ("offline", "live"):
            with tempfile.TemporaryDirectory() as directory:
                work = Path(directory)
                tools = t.fixtures(work, mode)
                config = json.loads((work/"config.json").read_text())
                api = json.loads((work/"api.json").read_text())
                self.assertEqual(tools, api["t03"]["tools"])
                self.assertEqual(api["t03"]["transport"], "stdio")
                for name in t.CASES:
                    source = (t.HERE/"sql"/(name+".sql")).read_bytes()
                    copy = (work/(name+".sql")).read_bytes()
                    self.assertEqual(source == copy, name != "t03_06" or mode == "live")
                    self.assertEqual(api["sql_" + name], {"sql": [name + ".sql"]})
                self.assertEqual(config["DBType"], "sqlserver" if mode == "live" else "duckdb")
                if mode == "live":
                    self.assertEqual(tools[0], t.IDENTITY)
                    self.assertEqual((config["DBHost"], config["DBPort"], config["DBName"], config["DBUser"]),
                                     ("127.0.0.1", "11433", t.b.DB, t.LOGIN))
                    self.assertFalse(config["DBTrustServerCertificate"])
                    self.assertEqual(config["DBPasswordEnv"], t.b.PASSWORD)
                    self.assertNotIn("DBPassword", config)
                else:
                    self.assertNotIn(t.IDENTITY, tools)
                    self.assertNotIn("DBHost", config)
                    self.assertNotIn("DBCAFile", config)


class Lifecycle(unittest.TestCase):
    def simulate(self, scenario, root):
        # CA読込・非表示入力・本体起動を差し替え、誤指定でも実接続先へ到達させない。
        secret = " " + secrets.token_urlsafe(24) + '"日本+ '
        output = io.StringIO()
        original_popen, original_exchange = subprocess.Popen, t.exchange
        dirs = []
        def child(args, **kwargs):
            work = Path(kwargs["cwd"])
            dirs.append(work)
            self.assertTrue(kwargs["env"][t.b.PASSWORD] == secret)
            self.assertTrue(all(secret not in item for item in args))
            for file in work.iterdir():
                t.a.inspect_private(file.read_bytes(), [secret])
            if scenario == "spawn":
                raise FileNotFoundError()
            return original_popen([sys.executable, "-E", "-s", "-B", str(Path(__file__).resolve()),
                                   "--mock-child", scenario], **kwargs)

        def exchange(*args):
            return original_exchange(*args, timeout=0.7 if scenario == "timeout" else 5)
        before = set(root.iterdir())
        with redirect_stdout(output), redirect_stderr(output), patch.object(t, "verify", return_value={}), \
                patch.object(t.platform, "system", return_value="Darwin"), \
                patch.object(t.platform, "machine", return_value="arm64"), \
                patch.object(sys.stdin, "isatty", return_value=True), patch.object(output, "isatty", return_value=True), \
                patch.object(t.ssl.SSLContext, "load_verify_locations"), patch.object(t.b, "read_password", return_value=secret), \
                patch.object(t.subprocess, "Popen", child), patch.object(t, "exchange", exchange):
            code = t.run("live", root, root)
        created = set(root.iterdir()) - before
        self.assertEqual(len(created), 1)
        raw = (created.pop()/"result.json").read_bytes()
        t.a.inspect_private(output.getvalue(), [secret])
        t.a.inspect_private(raw, [secret])
        t.a.inspect_json(t.a.read_json(raw), [secret])
        r = json.loads(raw)
        self.assertTrue(dirs and not any(path.exists() for path in dirs) and r["fixtures_removed"])
        if scenario != "spawn":
            self.assertTrue(r["reaped"])
            with self.assertRaises(ProcessLookupError):
                os.kill(r["pid"], 0)
        self.assertEqual(code, 0 if scenario == "success" else 1)
        self.assertEqual(r["status"], "PASS" if code == 0 else "FAIL")
        return r

    def test_stop_and_cleanup(self):
        for scenario, phase in (("spawn", "起動・初期化"), ("wrong_target", t.IDENTITY),
                                ("no_reply", "t03_02"), ("timeout", "t03_02"), ("invalid_json", "t03_02"),
                                ("id", "t03_02"), ("sql_error", "t03_02"), ("exit", "EOF・ログ照合")):
            with self.subTest(scenario=scenario), tempfile.TemporaryDirectory() as directory:
                r = self.simulate(scenario, Path(directory))
                self.assertEqual(r["phase"], phase)
                if phase in (t.IDENTITY, "t03_02"):
                    self.assertEqual(r["runs"][-1]["id"], phase)
                    self.assertEqual(r["runs"][-1]["status"], "FAIL")
                if scenario == "timeout":
                    self.assertEqual(r["reason"], "時間上限")
                    self.assertTrue(r["forced"])
                if scenario == "exit":
                    self.assertEqual(r["exit_code"], 9)

    def test_privacy_and_separate_results(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            success = self.simulate("success", root)
            self.assertTrue(success["eof_stop"] and not success["forced"])
            self.assertTrue(success["runs"][0]["target_match"])
            first = next(root.glob("*/result.json"))
            contents = first.read_bytes()
            for scenario in ("leak_reply", "leak_log"):
                r = self.simulate(scenario, root)
                self.assertEqual(r["reason"], "privacy")
            self.assertEqual(len(list(root.glob("*/result.json"))), 3)
            self.assertTrue(first.read_bytes() == contents)


if __name__ == "__main__":
    if sys.argv[1:2] == ["--mock-child"]:
        sys.exit(mock_child(sys.argv[2]))
    unittest.main()
