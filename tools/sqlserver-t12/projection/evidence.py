"""T12-Dの固定契約と、Goが採取した位置列から完全なケース記録を照合する。"""
import json
import re
from pathlib import Path

SCHEMAS = json.loads(Path(__file__).with_name("schemas.json").read_bytes())
DIRECT = {"nyanRunSQL", "MCP HTTP/via_sql", "MCP stdio/via_sql"}
SQL_SCHEMA_ROUTES = {"HTTP", "内部API"}
FIRST_ROUTES = ["HTTP", "JSON-RPC", "内部API", "nyanCallMe", "nyanRunSQL"]
RAW_NUMBERS = {"int", "int16", "int32", "int64", "float32", "float64"}


def same(actual, expected):
    """JSON数値は値で照合し、true/falseを数値として受理しない。"""
    if type(expected) in (int, float):
        return type(actual) in (int, float) and actual == expected
    if type(actual) is not type(expected):
        return False
    if isinstance(expected, dict):
        return actual.keys() == expected.keys() and all(same(actual[k], v) for k, v in expected.items())
    if isinstance(expected, list):
        return len(actual) == len(expected) and all(same(a, e) for a, e in zip(actual, expected))
    return actual == expected


def fields(value, names):
    return isinstance(value, dict) and value.keys() == set(names.split())


def column_valid(col, pos, alias):
    if not fields(col, "Position Name DBType ScanType Nullable Length Precision Scale"):
        return False
    name = col["Name"]
    if (type(col["Position"]) is not int or col["Position"] != pos or not isinstance(name, str)
            or not re.fullmatch(r"[^\x00-\x1f\x7f]{0,128}", name) or (alias is not None and name != alias)):
        return False
    for key in ("DBType", "ScanType"):
        if not isinstance(col[key], str) or not re.fullmatch(r"[A-Za-z0-9_.*\[\]{} ]{0,40}", col[key]):
            return False
    for key in ("Length", "Precision", "Scale"):
        n = col[key]
        if n is not None and (type(n) is not int or not -(2**63) <= n < 2**63):
            return False
    return (type(col["Nullable"]) in (bool, type(None))
            and (col["Precision"] is None) == (col["Scale"] is None))


def raw_valid(raw, case, offline):
    if not fields(raw, "Columns Rows ExtraRow ExtraSet RowsErr Close"):
        return False
    if raw["ExtraRow"] is not False or raw["ExtraSet"] is not False or (raw["RowsErr"], raw["Close"]) != ("正常", "正常"):
        return False
    columns, rows = raw["Columns"], raw["Rows"]
    if type(columns) is not list or len(columns) != len(case["columns"]):
        return False
    if not all(column_valid(col, i, alias) for i, (col, alias) in enumerate(zip(columns, case["columns"]), 1)):
        return False
    if type(rows) is not list or len(rows) != len(case["rows"]):
        return False
    for row, want in zip(rows, case["rows"]):
        if type(row) is not list or len(row) != len(columns) or len(row) != len(want):
            return False
        for v, n in zip(row, want):
            if not fields(v, "Known GoType Value") or v["Known"] is not True or not same(v["Value"], n):
                return False
            types = {"int64"} if offline else RAW_NUMBERS
            if not isinstance(v["GoType"], str) or v["GoType"] not in ({"<nil>"} if n is None else types):
                return False
    return True


def route_names(routes):
    if type(routes) is not list or len(routes) != 9:
        return []
    names = [r.get("Name") if isinstance(r, dict) else None for r in routes]
    if not all(isinstance(name, str) for name in names) or names[:5] != FIRST_ROUTES:
        return []
    for offset, transport in ((5, "MCP HTTP"), (7, "MCP stdio")):
        if set(names[offset:offset+2]) != {transport + "/via_api", transport + "/via_sql"}:
            return []
    return names


def positions_valid(value):
    return value is None or (type(value) is list and all(type(pos) is int for pos in value))


def routes_valid(data, case):
    raw = data["Raw"]
    names = [col["Name"] for col in raw["Columns"]]
    last = {}
    earlier = []
    for pos, name in enumerate(names, 1):
        if name in last and raw["Rows"]:
            earlier.append(last[name])
        last[name] = pos
    rows = [{key: row[pos-1]["Value"] for key, pos in last.items()} for row in raw["Rows"]]
    comparison = dict(ColumnCount=True, Aliases=True, RowCount=True, PositionValues=True,
                      DuplicateNames=len(last) < len(names), EarlierSameNamePositions=earlier or None)
    if not same(data["Comparison"], comparison) or not positions_valid(data["Comparison"]["EarlierSameNamePositions"]):
        return False

    # 固定SQL APIの入力は全19件が適合。明示スキーマ・自動スキーマの全体を比較する。
    contract = SCHEMAS["api"][case["api"]]
    sql = SCHEMAS["outputs"][contract["output"]]
    if (not same(data["InputSchema"], SCHEMAS["inputs"][contract["input"]])
            or data["InputMatch"] is not True or not same(data["OutputSchema"], sql)):
        return False
    # 外側の成功応答はGoのShapeMatchで検査済み。この固定契約で列に課す制約はキー集合のみ。
    item = sql["properties"]["result"]["items"]
    sql_fits = item["additionalProperties"] or all(set(row) == set(item["required"]) for row in rows)
    findings = []
    for r in data["Routes"]:
        name = r["Name"]
        expected_rows = None if not rows and name in DIRECT else rows
        if name in SQL_SCHEMA_ROUTES:
            schema, fits = sql, sql_fits
        elif name.startswith("MCP "):
            # 固定ツールのrowsはオブジェクト配列またはnull。両MCP表現の一致はGoで照合する。
            schema, fits = SCHEMAS["mcp_output"], True
        else:
            schema, fits = None, False
        expected = dict(Name=name, Rows=expected_rows, ConfirmedLostPositions=earlier or None,
                        ShapeMatch=True, ValuesMatch=True, OutputSchema=schema,
                        SchemaChecked=schema is not None, SchemaMatch=fits)
        if not same(r, expected) or not positions_valid(r["ConfirmedLostPositions"]):
            return False
        if earlier and name == "HTTP":
            findings.append("同名列による値欠落")
        if schema is not None and not fits:
            findings.append(name + "出力スキーマ不適合")
    return same(data["Findings"], findings or None)


def case_valid(data, case, offline):
    keys = "Case Prepared Arguments InputSchema OutputSchema InputMatch Raw Comparison Routes Findings"
    if not fields(data, keys + (" ProbeBindings" if offline else "")):
        return False
    fixed = dict(ID=case["id"], API=case["api"], Query=case["query"], Params=case["params"],
                 Args=case["args"], Columns=case["columns"], Rows=case["rows"])
    if not same(data["Case"], fixed) or not isinstance(data["Prepared"], str) or data["Prepared"].split() != case["query"].split():
        return False
    args = [dict(Known=True, GoType="float64", Value=v) for v in case["args"]]
    names = route_names(data["Routes"])
    if not names or not same(data["Arguments"], args) or not raw_valid(data["Raw"], case, offline):
        return False
    if offline:
        bindings = [dict(Route=name, Arguments=args) for name in ["位置観測", *names]]
        if not same(data["ProbeBindings"], bindings):
            return False
    return routes_valid(data, case)


def cases_complete(events, cases, *, offline=False):
    if len(cases) != 19 or len(events) != 2 * len(cases):
        return False
    for i, case in enumerate(cases):
        begin, event = events[2*i:2*i+2]
        if (not same(begin, dict(kind="begin", data=case["id"]))
                or not fields(event, "kind data") or event["kind"] != "case"
                or not case_valid(event["data"], case, offline)):
            return False
    return True
