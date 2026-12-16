"""T02-Bの製品出力をメモリ内で判定する。例外には固定の分類だけを使う。"""

import json
import sys

import run as a

sys.path.insert(0, str(a.T01))
from t01 import PASSWORD, PROTOCOL, REFERENCE

AUTH = "SQL Server認証に失敗しました"
TOOLS = ("select_one", "connection_info")
require = a.require


def check_logs(raw, level, negative, markers):
    require(0 < len(raw) <= a.MAX_STREAM_BYTES, "stderr size")
    a.inspect_private(raw, markers)
    logs = [a.read_json(line) for line in raw.splitlines()]
    for event in logs:
        a.inspect_json(event, markers)
        require(isinstance(event, dict), "log object")
    events = [event.get("msg") for event in logs]
    expected = ["starting", "config_loaded"]
    expected += (["database_connect_failed"] if negative else
                 ["api_config_loaded", "mcp_stdio_starting", "mcp_stdio_stopped"])
    require(events == expected, "startup boundary")
    require(logs[0].get("binary_version") == a.VERSION and logs[0].get("go_version") == "go1.27.4",
            "product identity")
    if negative:
        error = logs[-1]
        fields = {"time", "level", "msg", "error_type", "database_type", "database_error"}
        if level == "debug":
            fields.add("error_detail")
            require(error.get("error_detail") == AUTH, "debug classification")
        require(set(error) == fields and error.get("level") == "ERROR"
                and error.get("database_type") == "sqlserver"
                and error.get("error_type") == "main.sqlServerConnectionError"
                and error.get("database_error") == AUTH, "authentication classification")


def tool_body(result):
    blocks = result.get("content")
    require(set(result) <= {"content", "structuredContent", "isError"} and result.get("isError", False) is False
            and isinstance(blocks, list) and len(blocks) == 1 and isinstance(blocks[0], dict)
            and set(blocks[0]) == {"type", "text"} and blocks[0]["type"] == "text"
            and isinstance(blocks[0]["text"], str), "tool content")
    body = result.get("structuredContent")
    require(isinstance(body, dict)
            and json.dumps(body, sort_keys=True) == json.dumps(a.read_json(blocks[0]["text"]), sort_keys=True),
            "tool representations")
    return body


def identity(body, db, login, row):
    # 2表現がJSON型を含めて一致することを呼出元で検査済み。許容する2値だけを外して再検査する。
    require(set(body) == {"rows", "encryption"} and isinstance(body["rows"], list)
            and len(body["rows"]) == 1 and isinstance(body["rows"][0], dict), "identity shape")
    data = body["rows"][0].copy()
    require(data.pop("db_name", None) == db and data.pop("login_name", None) == login, "target mismatch")
    a.inspect_json({"rows": [data], "encryption": body["encryption"]}, [db, login])
    require(set(data) == set(REFERENCE) | {"session_id", "can_view_connections"}, "identity fields")
    row["reference_matches"] = {k: type(data[k]) is type(v) and data[k] == v for k, v in REFERENCE.items()}
    require(all(row["reference_matches"].values()), "server reference mismatch")
    session, permission = data["session_id"], data["can_view_connections"]
    require(type(session) is int and session > 0 and type(permission) is int and permission in (0, 1),
            "session evidence")
    encryption = body["encryption"]
    if permission:
        require(isinstance(encryption, list) and len(encryption) == 1 and isinstance(encryption[0], dict)
                and set(encryption[0]) == {"session_id", "encrypt_option"}
                and type(encryption[0]["session_id"]) is int and encryption[0]["session_id"] == session
                and encryption[0]["encrypt_option"] == "TRUE", "session encryption")
    else:
        require(encryption is None, "session encryption")
    row.update(target_match=True, encrypt_option="TRUE" if permission else "unobserved")


def response(line, number, passwords, db, login, row):
    require(line.endswith(b"\n") and line.count(b"\n") == 1 and len(line) <= a.MAX_EMBEDDED_BYTES, "MCP frame")
    markers = passwords if number == 4 else [*passwords, db, login]
    a.inspect_private(line, markers)
    payload = a.read_json(line)
    a.inspect_json(payload, markers)
    require(isinstance(payload, dict) and set(payload) == {"jsonrpc", "id", "result"}
            and payload["jsonrpc"] == "2.0" and type(payload["id"]) is int and payload["id"] == number
            and isinstance(payload["result"], dict), "MCP envelope")
    result = payload["result"]
    if number == 1:
        caps, server = result.get("capabilities"), result.get("serverInfo")
        require(result.get("protocolVersion") == PROTOCOL and isinstance(caps, dict)
                and isinstance(caps.get("tools"), dict) and isinstance(server, dict)
                and server.get("name") == "t01" and server.get("version") == a.VERSION, "initialize")
        row["initialize"] = True
    elif number == 2:
        tools = result.get("tools")
        require(isinstance(tools, list) and len(tools) == 2
                and all(isinstance(t, dict) and isinstance(t.get("inputSchema"), dict)
                        and t["inputSchema"].get("type") == "object" for t in tools)
                and {t.get("name") for t in tools} == set(TOOLS), "tools/list")
        row["tools_list"] = True
    elif number == 3:
        require(json.dumps(tool_body(result), sort_keys=True) == '{"rows": [{"ok": 1}]}', "select one")
        row["select_one"] = True
    else:
        require(number == 4, "unexpected response")
        identity(tool_body(result), db, login, row)


def inspect_failed_capture(out, err, negative, passwords, db, login):
    """途中停止でも回収した両ストリームを走査する。欠損・過大・解析不能は合格にしない。"""
    markers = [*passwords, db, login]
    a.inspect_private(err, markers)
    a.inspect_private(out, passwords)
    for line in err.splitlines():
        a.inspect_json(a.read_json(line), markers)
    for number, line in enumerate(out.splitlines(keepends=True), 1):
        if number == 4 and not negative:
            response(line, number, passwords, db, login, {})
        else:
            a.inspect_private(line, markers)
            a.inspect_json(a.read_json(line), markers)
