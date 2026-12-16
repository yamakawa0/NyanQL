"""T02の出力判定のみを合成データで検査する。入力値・応答・例外原文は表示しない。"""

import json
import secrets
import unittest
from urllib.parse import quote, quote_plus

import run


def wire(obj):
    return json.dumps(obj, ensure_ascii=False).encode()


def init_reply():
    return {"jsonrpc": "2.0", "id": 1, "result": {"protocolVersion": "2025-11-25", "capabilities": {},
                                                  "serverInfo": {"name": "t01", "version": run.VERSION}}}


def logs(value="test", level="info", failure=False):
    entries = [{"msg": "starting", "binary_version": run.VERSION, "go_version": "go1.27.4", "config_version": value},
               {"msg": "config_loaded", "source": "flag", "file": "config.json"}]
    if failure:
        error = {"msg": "database_connect_failed", "level": "ERROR", "database_type": "sqlserver",
                 "database_error": run.CLASS["config"], "error_type": "main.sqlServerConnectionError"}
        if level == "debug":
            error["error_detail"] = run.CLASS["config"]
        entries.append(error)
    else:
        entries.extend([{"msg": "api_config_loaded", "file": "api.json", "api_count": 3},
                        {"msg": "mcp_stdio_starting", "api": "t01"}, {"msg": "mcp_stdio_stopped", "api": "t01"}])
    return b"\n".join(wire({"time": "2026-12-17T00:00:00Z", "level": "INFO", **entry}) for entry in entries)


def named_reply(secret, escaped=False):
    reply = init_reply()
    reply["result"]["serverInfo"]["name"] = secret
    data = wire(reply)
    if escaped:
        # テスト用の文字集合はBMP。引用符等も含め、値の全コード単位をJSONエスケープにする。
        encoded = '"' + "".join(f"\\u{ord(c):04x}" for c in secret) + '"'
        data = data.replace(wire(secret), encoded.encode())
    return data


def diagnosed(action, expected):
    try:
        action()
    except run.Failure as err:
        return err.args == (expected,)
    except Exception:
        return False
    return expected == "PASS"


class OutputChecks(unittest.TestCase):
    def check_wire(self, expected, markers, out, err=None, level="info", case="control"):
        if err is None:
            err = logs()
        self.assertTrue(diagnosed(lambda: run.check_output(case, level, out, err, markers, {}), expected))

    def test_full_secret(self):
        # 個別の英数字部分は登録せず、毎回生成するパスワード全体だけを照合する。
        for index, special in enumerate(("", '"', "\\", "'", "/", ":", ";", "&", "%", "+", " ", "日本語",
                                         '"\\\'/ :;&%+日本語')):
            secret = secrets.token_hex(9) + special + secrets.token_hex(9)
            markers = [secret]
            nested = {"items": [{secret: "key"}, {"value": secret}]}
            variants = {"json": named_reply(secret), "unicode": named_reply(secret, escaped=True),
                        "percent": named_reply(quote(secret, safe="")), "form": named_reply(quote_plus(secret)),
                        "literal_plus": named_reply(quote(secret, safe="+"))}
            for name, fields in (
                    ("nested value", {"items": [{"value": secret}]}),
                    ("nested key", {"items": [{secret: None}]}),
                    ("structuredContent", {"structuredContent": nested}),
                    ("content.text", {"content": [{"type": "text", "text": json.dumps(nested)}]})):
                reply = init_reply()
                reply["result"].update(fields)
                variants[name] = wire(reply)
            for name, data in variants.items():
                with self.subTest(character=index, representation=name):
                    self.check_wire("privacy", markers, data)
            with self.subTest(character=index, representation="raw"):
                self.assertTrue(diagnosed(lambda: run.inspect_private(secret.encode(), markers), "privacy"))
            for level in ("info", "debug"):
                with self.subTest(character=index, representation="log", level=level):
                    self.check_wire("privacy", markers, b"", logs(secret, level, failure=True), level, "A01")

    def test_init_contract(self):
        for container, field, bad in (
                ("root", "jsonrpc", "1.0"), ("root", "jsonrpc", 2.0), ("root", "id", True),
                ("root", "id", 1.0), ("root", "id", 2), ("root", "id", "1"),
                ("root", "error", None), ("root", "result", []),
                ("result", "protocolVersion", "invalid"), ("result", "serverInfo", []),
                ("serverInfo", "version", "invalid")):
            reply = init_reply()
            dest = {"root": reply, "result": reply["result"], "serverInfo": reply["result"]["serverInfo"]}[container]
            dest[field] = bad
            with self.subTest(container=container, field=field, bad_type=type(bad).__name__):
                reason = "control envelope" if container == "root" and field != "result" else "control initialize"
                self.check_wire(reason, [], wire(reply))
        for field in ("jsonrpc", "id", "result", "protocolVersion", "serverInfo", "version"):
            reply = init_reply()
            if field in reply:
                del reply[field]
            elif field in reply["result"]:
                del reply["result"][field]
            else:
                del reply["result"]["serverInfo"][field]
            with self.subTest(missing=field):
                reason = "control envelope" if field in ("jsonrpc", "id") else "control initialize"
                self.check_wire(reason, [], wire(reply))
        good = wire(init_reply())
        for index, (data, reason) in enumerate(((good, "PASS"), (b"[]", "control envelope"),
                   (good + b"\n" + good, "MCP framing"), (good + good, "invalid JSON"),
                   (b"{", "invalid JSON"), (good + b" trailing", "invalid JSON"), (b"", "control envelope"))):
            with self.subTest(framing=index):
                self.check_wire(reason, [], data)

    def test_incomplete_inspection(self):
        def extra(value):
            reply = init_reply()
            reply["result"]["_meta"] = value
            return wire(reply)

        deep = "test"
        for _ in range(run.MAX_JSON_DEPTH + 1):
            deep = [deep]
        embedded = "{}"
        for _ in range(run.MAX_EMBEDDED_LEVELS):
            embedded = json.dumps({"inside": embedded})
        for index, (data, err, reason) in enumerate((
                (wire(init_reply()), b"", "missing stderr"), (wire(init_reply()), b"{", "invalid JSON"),
                (wire(init_reply()), b'{}', "invalid log event"), (b"\xff", logs(), "invalid UTF-8"),
                (b'{"id":true,"id":1}', logs(), "duplicate JSON key"),
                (extra({"type": "text", "text": "unfinished"}), logs(), "invalid JSON"),
                (extra({"type": "text", "text": 7}), logs(), "invalid MCP text"),
                (extra(deep), logs(), "JSON depth limit"), (extra(embedded), logs(), "embedded JSON depth limit"),
                (extra({"type": "text", "text": " " * run.MAX_EMBEDDED_BYTES + "{}"}), logs(),
                 "embedded JSON size limit"),
                (b" " * (run.MAX_STREAM_BYTES + 1), logs(), "stream size limit"),
                (extra("%2525252540"), logs(), "URL nesting limit"))):
            with self.subTest(incomplete=index):
                self.check_wire(reason, [], data, err)

    def test_synthetic_authentication_outputs(self):
        # Bの接続先照合は成功したツール応答でだけ行う。両パスワードはその応答でも禁止。
        correct = secrets.token_hex(12) + '"+ 日本'
        wrong = secrets.token_hex(12) + "\\&%;"
        passwords = [correct, wrong]
        db, login = secrets.token_hex(12), secrets.token_hex(12)
        expected = {"rows": [{"db_name": db, "login_name": login}]}
        body = {"structuredContent": expected, "content": [{"type": "text", "text": json.dumps(expected)}]}
        reply = {"jsonrpc": "2.0", "id": 4, "result": body}
        def inspect_identity(payload):
            run.inspect_private(payload, passwords)
            decoded = run.read_json(payload)
            run.inspect_json(decoded, passwords)
            result = decoded["result"]
            # この合成応答で許可する照合値は、既知の2フィールドの完全一致だけ。
            run.require(set(decoded) == {"jsonrpc", "id", "result"} and decoded["jsonrpc"] == "2.0"
                        and type(decoded["id"]) is int and decoded["id"] == 4
                        and set(result) == {"structuredContent", "content"}
                        and result["structuredContent"] == expected, "identity")
            content = result["content"]
            run.require(len(content) == 1 and set(content[0]) == {"type", "text"}
                        and content[0]["type"] == "text"
                        and run.read_json(content[0]["text"]) == expected, "identity")

        self.assertTrue(diagnosed(lambda: inspect_identity(wire(reply)), "PASS"))
        for index, unexpected in enumerate((
                {"rows": [{"db_name": db, "login_name": db}]},
                {"rows": [{"db_name": db, "login_name": login}], "note": login})):
            with self.subTest(identity=index):
                body["content"][0]["text"] = json.dumps(unexpected)
                self.assertTrue(diagnosed(lambda: inspect_identity(wire(reply)), "identity"))
        # 両表現が一致していても、期待した専用ログインと異なれば失敗。
        mismatch = {"rows": [{"db_name": db, "login_name": db}]}
        body.update(structuredContent=mismatch, content=[{"type": "text", "text": json.dumps(mismatch)}])
        self.assertTrue(diagnosed(lambda: inspect_identity(wire(reply)), "identity"))
        body.update(structuredContent=expected, content=[{"type": "text", "text": json.dumps(expected)}])
        reply["unexpected"] = db
        self.assertTrue(diagnosed(lambda: inspect_identity(wire(reply)), "identity"))
        del reply["unexpected"]
        for level in ("info", "debug"):
            self.check_wire("PASS", passwords + [db, login], b"", logs(level=level, failure=True), level, "A01")
            for index, value in enumerate((*passwords, db, login)):
                with self.subTest(level=level, value=index):
                    self.check_wire("privacy", passwords + [db, login], b"", logs(value, level, True), level, "A01")
        for index, secret in enumerate(passwords):
            with self.subTest(password=index):
                body["content"][0]["text"] = json.dumps({"extra": secret})
                self.assertTrue(diagnosed(lambda: inspect_identity(wire(reply)), "privacy"))


if __name__ == "__main__":
    unittest.main()
