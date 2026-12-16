"""T02-B判定・実行制御の合成回帰。製品のライブ接続入口は呼び出さない。"""

from contextlib import redirect_stderr, redirect_stdout
from copy import deepcopy
import io
import json
import os
from pathlib import Path
import secrets
import select
import subprocess
import sys
import tempfile
import termios
import time
import unittest
from unittest.mock import patch
from urllib.parse import quote_plus

import b_output as check
import live_b as b
import rehearse_b
import run as a
from test_output import init_reply, logs, wire


def tool(body):
    return {"content": [{"type": "text", "text": json.dumps(body)}], "structuredContent": body}


def frame(number, result):
    return wire({"jsonrpc": "2.0", "id": number, "result": result}) + b"\n"


class SyntheticCase(unittest.TestCase):
    def setUp(self):
        self.db, self.login = ["mock_" + secrets.token_hex(8) for _ in range(2)]
        self.passwords = [secrets.token_hex(8) + ' "+日本 ', secrets.token_hex(8) + "\\&%"]
        self.body = {"encryption": None, "rows": [{**check.REFERENCE, "db_name": self.db, "login_name": self.login,
                                                   "can_view_connections": 0, "session_id": 81}]}
        self.init = init_reply()["result"]
        self.init["capabilities"] = {"tools": {}}
        self.tools = {"tools": [{"name": name, "inputSchema": {"type": "object"}} for name in check.TOOLS]}
        self.normal = [self.init, self.tools, tool({"rows": [{"ok": 1}]}), tool(self.body)]

    def parse(self, line, number):
        row = {}
        check.response(line, number, self.passwords, self.db, self.login, row)
        return row


class Output(SyntheticCase):
    def test_four_responses(self):
        for number, value in enumerate(self.normal, 1):
            self.parse(frame(number, value), number)
        body = deepcopy(self.body)
        body["rows"][0]["can_view_connections"] = 1
        body["encryption"] = [{"session_id": 81, "encrypt_option": "TRUE"}]
        self.assertEqual(self.parse(frame(4, tool(body)), 4)["encrypt_option"], "TRUE")

    def test_envelope_and_result_types(self):
        for number, value in enumerate(self.normal, 1):
            for name, bad in (("jsonrpc", 2), ("id", True), ("id", number + 1), ("result", []), ("error", None)):
                data = {"jsonrpc": "2.0", "id": number, "result": value, name: bad}
                with self.assertRaises(a.Failure):
                    self.parse(wire(data) + b"\n", number)
        for number, value in ((1, {**self.init, "protocolVersion": "invalid"}),
                              (1, {**self.init, "serverInfo": {"name": "t01", "version": "invalid"}}),
                              (2, {"tools": [self.tools["tools"][0]] * 2}),
                              (3, tool({"rows": [{"ok": True}]})), (3, tool({"rows": []})),
                              (3, {**tool({"rows": [{"ok": 1}]}), "isError": True})):
            with self.assertRaises(a.Failure):
                self.parse(frame(number, value), number)
        for data in (b"{\n", b'{"id":1,"id":1}\n', b"\xff\n", frame(1, self.init).rstrip(),
                     frame(1, self.init) * 2, b" " * a.MAX_EMBEDDED_BYTES + b"\n"):
            with self.assertRaises(a.Failure):
                self.parse(data, 1)

    def test_target_exceptions(self):
        for key, value in (("db_name", self.login), ("login_name", self.db), ("edition", self.db),
                           ("product_version", "0.0.0.0"), ("compatibility_level", True),
                           ("session_id", True), ("can_view_connections", 1), ("extra", self.login)):
            body = deepcopy(self.body)
            body["rows"][0][key] = value
            with self.assertRaises(a.Failure):
                self.parse(frame(4, tool(body)), 4)
        for key in ("content", "structuredContent"):
            bad = tool(self.body)
            bad[key] = tool({"unexpected": self.db})[key]
            with self.assertRaises(a.Failure):
                self.parse(frame(4, bad), 4)
        for identifier in (self.db, self.login):
            for number, result in enumerate(self.normal, 1):
                with self.assertRaises(a.Failure):
                    self.parse(frame(number, {**result, "unexpected": [identifier]}), number)
            with self.assertRaises(a.Failure):
                check.check_logs(logs(identifier), "info", False, [*self.passwords, self.db, self.login])

    def test_both_passwords_all_surfaces(self):
        for password in self.passwords:
            escaped = "".join(f"\\u{ord(ch):04x}" for ch in password)
            for value in (password, quote_plus(password), '{"inside":{"nested":"' + escaped + '"}}'):
                for number, original in enumerate(self.normal, 1):
                    with self.assertRaisesRegex(a.Failure, "^privacy$"):
                        self.parse(frame(number, {**original, "unexpected": {value: value}}), number)
                for level in b.LEVELS:
                    with self.assertRaisesRegex(a.Failure, "^privacy$"):
                        check.check_logs(logs(value, level, True), level, True, self.passwords)
            for surface in ("structuredContent", "content"):
                body = tool(self.body)
                body[surface] = tool({"hidden": password})[surface]
                with self.assertRaisesRegex(a.Failure, "^privacy$"):
                    self.parse(frame(4, body), 4)

    def test_authentication_boundary(self):
        for level in b.LEVELS:
            good = logs(level=level, failure=True).replace(a.CLASS["config"].encode(), check.AUTH.encode())
            check.check_logs(good, level, True, self.passwords)
            for message in [*a.CLASS.values(), "unknown"]:
                with self.assertRaises(a.Failure):
                    check.check_logs(good.replace(check.AUTH.encode(), message.encode()), level, True, self.passwords)
            for event in ("api_config_loaded", "http_server_starting", "mcp_stdio_starting"):
                with self.assertRaises(a.Failure):
                    check.check_logs(good + b'\n' + wire({"msg": event}), level, True, self.passwords)
            last = a.read_json(good.splitlines()[-1])
            for key, value in (("database_type", "unknown"), ("level", "INFO"), ("error_detail", "bad"),
                               ("raw_error", "bad")):
                raw = b"\n".join(good.splitlines()[:-1] + [wire({**last, key: value})])
                with self.assertRaises(a.Failure):
                    check.check_logs(raw, level, True, self.passwords)


class Execution(SyntheticCase):
    # 子には合成フレームだけを送り、stdout/stderrに出ても試験プロセス内で回収する。
    def child(self, script, row, negative=False, timeout=2):
        with tempfile.TemporaryDirectory() as d:
            b.exchange([sys.executable, "-c", script], {}, d, negative, self.passwords, self.db, self.login,
                       "info", row, timeout)

    def script(self, frames, code=0, stderr=None, tail=b""):
        # この模擬子は資格情報を扱わない。実行引数には合成パスワードも渡さない。
        script = ["import sys", "sys.stderr.buffer.write(" + repr(stderr if stderr is not None else logs()) + ")",
                  "sys.stderr.flush()"]
        if frames:
            for number, data in enumerate(frames, 1):
                script.append("sys.stdin.buffer.readline()")
                if number == 2:
                    script.append("sys.stdin.buffer.readline()")
                script.extend(["sys.stdout.buffer.write(" + repr(data) + ")", "sys.stdout.flush()"])
            script.append("sys.stdin.buffer.read()")
        script.extend(["sys.stdout.buffer.write(" + repr(tail) + ")", "sys.exit(" + str(code) + ")"])
        return "\n".join(script)

    def test_multi_stream_eof_and_exits(self):
        frames = [frame(n, obj) for n, obj in enumerate(self.normal, 1)]
        script = self.script(frames)
        # stderrがパイプ容量を越えても、initializeの待機中に排出される。
        script = script.replace("import sys", "import sys\nsys.stderr.buffer.write(b' ' * 200000)")
        row = {}
        self.child(script, row)
        self.assertTrue(row["reaped"] and row["exit_code"] == 0 and not row["forced"] and row["eof_stop"])
        with self.assertRaisesRegex(a.Failure, "^missing response$"):
            self.child(self.script(frames[:1]).replace("sys.stdin.buffer.read()", "pass"), {})
        for data, code, tail in ((frames, 7, b""), (frames, 0, frames[0]), (frames[:1], 0, b""),
                                 ([frames[0], frames[2]], 0, b""), ([frames[0]] * 2, 0, b"")):
            with self.assertRaises(a.Failure):
                self.child(self.script(data, code, tail=tail), {}, timeout=0.6)

    def test_negative_stdout_and_exit(self):
        err = logs(failure=True).replace(a.CLASS["config"].encode(), check.AUTH.encode())
        row = {}
        self.child(self.script([], 1, err), row, True)
        self.assertTrue(row["stdout_empty"] and not row["forced"])
        for code, extra in ((0, b""), (2, b""), (1, frame(1, self.init))):
            with self.assertRaises(a.Failure):
                self.child(self.script([], code, err, extra), {}, True)

    def test_limits_timeout_launch_interrupt(self):
        for code in ("import time; time.sleep(5)", "import sys; sys.stderr.buffer.write(b'x' * 1100000)",
                     "import sys; sys.stdout.buffer.write(b'x' * 1100000)"):
            row = {}
            with self.assertRaises(a.Failure):
                self.child(code, row, True, 0.4)
            self.assertTrue(row["reaped"] and row["privacy"] != "PASS")
        with self.assertRaises(FileNotFoundError):
            b.exchange(["/nonexistent/t02-b"], {}, ".", True, self.passwords, self.db, self.login, "info", {})
        row = {}
        with self.assertRaises(KeyboardInterrupt):
            self.child("import os,signal,time; os.kill(os.getppid(),signal.SIGINT); time.sleep(10)", row)
        self.assertTrue(row["forced"] and row["reaped"])
        with self.assertRaises(ProcessLookupError):
            os.kill(row["pid"], 0)


class Gates(unittest.TestCase):
    def test_explicit_mode_and_stops(self):
        def cases(mode, level, approval=True, failure=None, special=True):
            calls, rows = [], []
            def launch(case, log_level, row):
                calls.append(case)
                a.require(case != failure, "synthetic stop")
            def authorize():
                calls.append("authorize")
                return approval
            try:
                b.sequence(mode, level, special, launch, authorize, rows)
            except a.Failure:
                pass
            return calls, rows
        calls, rows = cases("positive", None, special=False)
        self.assertEqual(calls, ["B01", "B01"])
        self.assertTrue(all(r["B02"] == "unconfirmed" for r in rows))
        for mode, level in (("", None), ("unexpected", "info"), ("approved-failure", None), ("positive", "info")):
            self.assertFalse(cases(mode, level)[0])
        for level in b.LEVELS:
            opts = b.arguments(["approved-failure", "--login", "nyanql_t02_login", "--level", level])
            self.assertEqual(cases(opts.mode, opts.level, False)[0], ["B01", "authorize"])
            self.assertEqual(cases(opts.mode, opts.level, failure="B01")[0], ["B01"])
            self.assertEqual(cases(opts.mode, opts.level, failure="B03")[0], ["B01", "authorize", "B03"])
            for failure in ("B04", None):
                self.assertEqual(cases(opts.mode, opts.level, failure=failure)[0],
                                 ["B01", "authorize", "B03", "B04"])
        self.assertFalse(b.special_condition("abc123"))
        self.assertTrue(b.special_condition(" abc123 "))

    def assert_cli_rejected(self, *args):
        # mainの入口で確認する。誤って解析を通過しても実行準備に進ませない。
        with patch.object(b.os, "umask", side_effect=AssertionError("引数解析を通過")), \
                patch.object(b, "read_password") as password, patch.object(b, "product") as product, \
                patch("builtins.input") as approval, redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as e:
            b.main(args)
        self.assertEqual(e.exception.code, 2)
        password.assert_not_called()
        product.assert_not_called()
        approval.assert_not_called()

    def test_cli_allowed_logins(self):
        for login in ("nyanql_probe_login", "nyanql_t02_login"):
            opts = b.arguments(["positive", "--login", login])
            self.assertEqual((opts.mode, opts.login, opts.level), ("positive", login, None))
        for level in b.LEVELS:
            opts = b.arguments(["approved-failure", "--login=nyanql_t02_login", "--level", level])
            self.assertEqual((opts.mode, opts.login, opts.level), ("approved-failure", "nyanql_t02_login", level))
            self.assert_cli_rejected("approved-failure", "--login", "nyanql_probe_login", "--level", level)

    def test_cli_no_default_target_or_attempt(self):
        self.assert_cli_rejected()
        self.assert_cli_rejected("positive")
        self.assert_cli_rejected("positive", "--login")
        self.assert_cli_rejected("positive", "--login", "nyanql_probe_login", "--level", "info")
        self.assert_cli_rejected("approved-failure")
        self.assert_cli_rejected("approved-failure", "--level", "info")
        self.assert_cli_rejected("approved-failure", "--login", "nyanql_t02_login")
        self.assert_cli_rejected("approved-failure", "--login", "nyanql_t02_login", "--level")
        self.assert_cli_rejected("approved-failure", "--login", "nyanql_probe_login")
        self.assert_cli_rejected("approved-failure", "--login", "nyanql_t02_login", "--level", "trace")
        for login in ("sa", "unlisted", "NYANQL_T02_LOGIN", ""):
            self.assert_cli_rejected("positive", "--login", login)
            for level in b.LEVELS:
                self.assert_cli_rejected("approved-failure", "--login", login, "--level", level)

    def test_cli_duplicate_options(self):
        for mode, level_args in (("positive", []), ("approved-failure", ["--level", "info"])):
            for first, second in (("nyanql_t02_login", "nyanql_t02_login"),
                                  ("nyanql_probe_login", "nyanql_t02_login"),
                                  ("nyanql_t02_login", "nyanql_probe_login")):
                self.assert_cli_rejected(mode, "--login", first, "--login=" + second, *level_args)
        for first in b.LEVELS:
            for second in b.LEVELS:
                self.assert_cli_rejected("approved-failure", "--login=nyanql_t02_login",
                                         "--level=" + first, "--level", second)
        self.assert_cli_rejected("positive", "approved-failure", "--login", "nyanql_t02_login", "--level", "info")

    def test_unsupported_platform_stops_runners(self):
        for system, machine in (("Linux", "arm64"), ("Darwin", "x86_64")):
            with self.subTest(system=system, machine=machine), \
                    patch.object(b.platform, "system", return_value=system), \
                    patch.object(b.platform, "machine", return_value=machine), \
                    patch.object(sys.stdin, "isatty", return_value=True), \
                    patch.object(sys.stderr, "isatty", return_value=True), \
                    patch.object(b.tempfile, "mkdtemp", side_effect=AssertionError("一時資材の作成")), \
                    patch.object(b, "verify", side_effect=AssertionError("候補の読込")):
                with self.assertRaisesRegex(a.Failure, "^platform$"):
                    b.main(["positive", "--login", "nyanql_probe_login"])
                with self.assertRaisesRegex(a.Failure, "^platform$"):
                    rehearse_b.main()

    def test_terminal_report_and_cleanup(self):
        # ライブ入口を模擬。CA・製品起動を両方差し替え、実ファイル・ネットワークを使用しない。
        for outcome in ("success", "stdout correct", "stdout wrong", "stderr correct", "stderr wrong", "interrupted"):
            secret = " " + secrets.token_urlsafe(24) + '"+ 日本 '
            wrong = secrets.token_urlsafe(32)
            captured = io.StringIO()
            fixtures = []
            def simulate(root, work, port, db, login, ca, correct, invalid, case, level, row):
                fixtures.append(work)
                self.assertTrue(correct == secret and invalid == wrong)
                if outcome == "interrupted":
                    raise KeyboardInterrupt
                if outcome != "success":
                    stream, marker = outcome.split()
                    script = ("import os,sys,json; sys.stdin.buffer.readline(); "
                              "data = json.dumps({'echo': os.environ['SYNTHETIC']}); "
                              f"print(json.dumps({{'nested': data}}), file=sys.{stream}); sys.exit(1)")
                    env = {"SYNTHETIC": correct if marker == "correct" else invalid}
                    b.exchange([sys.executable, "-c", script], env, work, False, [correct, invalid],
                               db, login, level, row)
            with tempfile.TemporaryDirectory() as directory, patch.object(b, "ROOT", Path(directory)), \
                    patch.object(b.platform, "system", return_value="Darwin"), \
                    patch.object(b.platform, "machine", return_value="arm64"), \
                    patch.object(b, "verify", return_value={}), patch.object(b.ssl.SSLContext, "load_verify_locations"), \
                    patch.object(b, "product", simulate), patch.object(b.getpass, "getpass", return_value=secret), \
                    patch.object(b.secrets, "token_urlsafe", return_value=wrong), redirect_stdout(captured), \
                    redirect_stderr(captured), patch.object(captured, "isatty", return_value=True), \
                    patch.object(sys.stdin, "isatty", return_value=True):
                code = b.main(["positive", "--login", b.LOGINS[1]])
                self.assertEqual(code, 0 if outcome == "success" else 1)
                results = list(Path(directory).glob("t02-b-live-*/result.json"))
                self.assertEqual(len(results), 1)
                record = results[0].read_bytes()
                if outcome.startswith(("stdout", "stderr")):
                    self.assertEqual(a.read_json(record)["runs"][0]["privacy"], "inspection failed")
                a.inspect_private(captured.getvalue(), [secret, wrong])
                a.inspect_private(record, [secret, wrong])
                a.inspect_json(a.read_json(record), [secret, wrong])
            self.assertTrue(fixtures and all(not path.exists() for path in fixtures))

    def test_hidden_terminal_input(self):
        # 対話端末のエコーと前後空白を実測。DB・製品・実CAには触れない。
        helper = """
import os, secrets, sys
from live_b import read_password
submitted = read_password()
sys.exit(0 if secrets.compare_digest(submitted.encode(), os.read(VERIFY_FD, 4096)) else 1)
"""
        master, slave = os.openpty()
        reader, writer = os.pipe()
        try:
            args = [sys.executable, "-E", "-s", "-B", "-c", helper.replace("VERIFY_FD", str(reader))]
            with subprocess.Popen(args, cwd=a.HERE, stdin=slave, stdout=slave, stderr=slave, pass_fds=(reader,),
                                  start_new_session=True) as proc:
                try:
                    captured = bytearray()
                    deadline = time.monotonic() + 4
                    while "（非表示） ".encode() not in captured:
                        self.assertTrue(select.select([master], [], [], max(0, deadline - time.monotonic()))[0])
                        captured.extend(os.read(master, 4096))
                    self.assertFalse(termios.tcgetattr(slave)[3] & termios.ECHO)
                    value = (" " + secrets.token_urlsafe(24) + '/"+日本 ').encode()
                    os.write(writer, value)
                    os.write(master, value + b"\n")
                    self.assertEqual(proc.wait(timeout=3), 0)
                    while select.select([master], [], [], 0)[0]:
                        captured.extend(os.read(master, 4096))
                    self.assertTrue(termios.tcgetattr(slave)[3] & termios.ECHO)
                    a.inspect_private(bytes(captured), [value.decode()])
                finally:
                    if proc.poll() is None:
                        proc.kill()
        finally:
            os.close(master)
            os.close(slave)
            os.close(reader)
            os.close(writer)


if __name__ == "__main__":
    unittest.main()
