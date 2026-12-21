"""上限拒否に成功外形や構造化データが混入したときの固定分類。"""
import base64
import binascii
import json

from cases import json_size


def identical(left, right):
    # JSONのtrueと1などを区別する。
    return json.dumps(left, sort_keys=True) == json.dumps(right, sort_keys=True)


def canonical_bytes(value):
    if type(value) is not str:
        return None
    try:
        raw = base64.b64decode(value, validate=True)
    except (ValueError, binascii.Error):
        return None
    return raw if base64.b64encode(raw).decode("ascii") == value else None


def complete_or_prefix(actual, expected):
    if not isinstance(actual, dict) or actual.keys() != expected.keys():
        return False
    for key, want in expected.items():
        value = actual[key]
        if identical(value, want):
            continue
        if type(value) is not str or type(want) is not str:
            return False
        if key == "bin":
            value, want = canonical_bytes(value), canonical_bytes(want)
            if value is None or want is None:
                return False
        if len(value) >= len(want) or not want.startswith(value):
            return False
    return True


def describe_rows(rows, expected, record):
    if rows is None:
        return "null返却", False
    if not isinstance(rows, list):
        return "値・型不一致", None
    record["observed_rows"] = len(rows)
    try:
        record["response_json_bytes"] = json_size(rows)
    except UnicodeEncodeError:
        return "値・型不一致", None
    if not rows:
        return "空配列返却", False
    if len(rows) == 1 and isinstance(rows[0], dict) and "bin" in rows[0]:
        raw = canonical_bytes(rows[0]["bin"])
        if raw is not None:
            record["decoded_length"] = len(raw)
    if len(rows) < len(expected):
        # 行不足は確定。受信行が期待行の順序付き部分列のときだけ部分結果とする。
        remaining = iter(expected)
        match = all(any(identical(actual, want) for want in remaining) for actual in rows)
        return "行数不足", True if match else None
    if identical(rows, expected):
        return "全行・全内容返却", False
    if len(rows) == len(expected) and all(complete_or_prefix(r, w) for r, w in zip(rows, expected)):
        return "内容切詰め", True
    return "値・型不一致", None


def describe_body(body, route, expected, record):
    if route == "a":
        valid = (type(body) is dict and set(body) == {"success", "status", "result"}
                 and body["success"] is True and type(body["status"]) is int and body["status"] == 200)
    else:
        valid = type(body) is dict and set(body) == {"value"}
    if valid:
        kind, partial = describe_rows(body["result" if route == "a" else "value"], expected, record)
    else:
        kind, partial = "判定不能", None
    record.update(row_class=kind, partial_response=partial)
    return kind
