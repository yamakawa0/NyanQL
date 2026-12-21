"""停止した要求の出力を固定分類する。子への送信・ファイルへの原文保存は行わない。"""
import json

from common import Failure, a, t05


def inspect_value(value, markers, depth=0, embedded=0):
    # 通常応答に加え、未知の平文エラーも診断する。JSON内のエスケープ・入れ子も検査する。
    a.require(depth <= a.MAX_JSON_DEPTH, "JSON depth limit")
    if isinstance(value, dict):
        for key, item in value.items():
            a.inspect_private(key, markers)
            inspect_value(item, markers, depth + 1, embedded)
    elif isinstance(value, list):
        for item in value:
            inspect_value(item, markers, depth + 1, embedded)
    elif isinstance(value, str):
        a.inspect_private(value, markers)
        if value.lstrip().startswith(("{", "[", '"')):
            a.require(embedded < a.MAX_EMBEDDED_LEVELS, "embedded JSON depth limit")
            a.require(len(value.encode("utf-8", errors="surrogatepass")) <= a.MAX_EMBEDDED_BYTES, "embedded JSON size limit")
            try:
                nested = a.read_json(value)
            except Failure:
                return
            inspect_value(nested, markers, depth + 1, embedded + 1)


def count_class(n):
    if type(n) is not int:
        return "unknown"
    return "one" if n == 1 else "zero" if n == 0 else "other"


def console(log):
    if log.get("level") == "DEBUG" and log.get("msg") == "script_console":
        return log.get("message")


def counts_and_progress(logs, case, work):
    found = {"first": [], "second": [], "tx": [], "js": []}
    for log in logs:
        message = console(log)
        if message in ("t08c-tx-ok", "t08c-tx-failed"):
            found["tx"].append("match" if message == "t08c-tx-ok" else "failed")
            found["js"].append(found["tx"][-1])
        for step in ("first", "second"):
            if case != "D02-multi" and message in tuple("t08c-" + step + "-" + n for n in ("one", "zero", "other", "unknown")):
                found[step].append(message.split("-")[-1])
                found["js"].append(step + "-" + found[step][-1])
            api = {"D02-multi": "pair", "D02-js": "second"}.get(case)
            if api is None or (case == "D02-js" and step == "first"):
                continue
            if (log.get("level") == "DEBUG" and log.get("msg") == "sql_mutation_completed"
                    and log.get("api") == api and log.get("file") == str(work / (step + ".sql"))):
                found[step].append(count_class(log.get("rows_affected")))
    return {key: vals[0] if len(vals) == 1 else "unknown" if not vals else "ambiguous"
            for key, vals in found.items() if key != "js"} | {"js_progress": found["js"]}


def frame_boundary(raw):
    if not raw:
        return "unknown"
    lines = raw.count(b"\n")
    if lines == 0:
        return "fragment"
    if lines == 1 and raw.endswith(b"\n"):
        return "single"
    return "multiple"


def text_block(body):
    blocks = body.get("content")
    if not isinstance(blocks, list) or len(blocks) != 1:
        return None
    block = blocks[0]
    if (isinstance(block, dict) and set(block) == {"type", "text"}
            and block["type"] == "text" and type(block["text"]) is str):
        return block["text"]
    return None


def frame_shape(raw, target_id, markers):
    a.inspect_private(raw, markers)
    result = dict(frame=frame_boundary(raw), json="unknown", rpc="unknown", id="unknown",
                  response="unknown", partial_success="unknown")
    if not raw:
        return result
    # 複数・断片も各部分を秘密検査。複数の内容は一要求に帰属させない。
    lines = raw.split(b"\n")
    if raw.endswith(b"\n"):
        lines.pop()
    parsed = 0
    msg = None
    for line in lines:
        try:
            msg = a.read_json(line)
        except Failure:
            continue
        inspect_value(msg, markers)
        parsed += 1
    result["json"] = "valid" if parsed == len(lines) else "invalid" if not parsed else "mixed"
    if result["frame"] != "single":
        return result
    result["response"] = "invalid"
    if not parsed or not isinstance(msg, dict):
        return result
    if "jsonrpc" in msg:
        result["rpc"] = "2.0" if msg["jsonrpc"] == "2.0" else "other"
    if type(msg.get("id")) is int:
        result["id"] = "match" if msg["id"] == target_id else "mismatch"
    if result["rpc"] != "2.0" or result["id"] != "match":
        return result
    if set(msg) == {"jsonrpc", "id", "error"} and isinstance(msg["error"], dict):
        err = msg["error"]
        if type(err.get("code")) is int and type(err.get("message")) is str and set(err) <= {"code", "message", "data"}:
            result["response"] = "other_error"
        return result
    body = msg.get("result")
    if set(msg) != {"jsonrpc", "id", "result"} or not isinstance(body, dict):
        return result
    if body.get("isError") is True and body == t05.ERROR:
        result.update(response="fixed_error", partial_success="no_payload")
        return result
    if not set(body) <= {"content", "isError", "structuredContent"}:
        return result
    content = text_block(body)
    if content is None:
        return result
    if body.get("isError") is True:
        result.update(response="other_error", partial_success="possible" if "structuredContent" in body else "unknown")
    elif body.get("isError", False) is False:
        try:
            payload = a.read_json(content)
        except Failure:
            return result
        if isinstance(payload, dict) != ("structuredContent" in body):
            return result
        if isinstance(payload, dict) and json.dumps(payload, sort_keys=True) != json.dumps(body["structuredContent"], sort_keys=True):
            return result
        result.update(response="normal", partial_success="possible")
    return result
