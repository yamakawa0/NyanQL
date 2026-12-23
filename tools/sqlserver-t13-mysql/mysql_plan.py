"""C01〜08。期待する公開応答、確定行、ドライバ境界の呼出しを製品とは独立に生成する。"""
import copy
import json
from pathlib import Path
import sys

HERE = Path(__file__).resolve().parent
A = HERE.parent / "sqlserver-t13"
sys.path.insert(0, str(A))
import plan

IDENTITY = {"db": "c_fixture", "engine": "8.3.0-offline", "session_id": 41}
BIND_TEXT = "O'Brien・日本語 SELECT '猫' \"二重引用\""
TYPES = dict(txt="猫🌸", empty_text="", missing=None, n=-2, whole=9007199254740991,
             amount="1234567890123456.2500", fraction=1.25, bit_col="\x01", flag=1,
             day="2026-01-02", clock="03:04:05", stamp="2026-01-02 03:04:05",
             zoned="2026-01-02 03:04:05", fixed_text="A", raw_fixed="A\x00",
             raw_var="\x00", raw_blob="ab", empty_blob="", json_text={"k": 1},
             json_blob={"k": 1}, doc=[1])


def queries():
    return {**json.loads((A / "sql.json").read_text()), **json.loads((HERE / "mysql.json").read_text())}


def public(route, result):
    if route == "child":
        return {"success": True, "status": 200, "result": result}
    return result


def groups():
    for name, sections in plan.groups("sqlite"):
        for section in sections:
            for case in section:
                case.args = copy.deepcopy(case.args)
                case.id = "C" + case.id[1:]
                case.markers = [m.replace("-sqlite", "-mysql") for m in case.markers]
                if case.op in ("engine", "types"):
                    case.want = public(case.route, [IDENTITY if case.op == "engine" else TYPES])
                if case.op == "native":
                    case.args = {"n": 2}
                if case.op == "bind":
                    case.args["text"] += ' "二重引用"'
                    case.want = public(case.route, [dict(first_value=BIND_TEXT, n=37, repeated=BIND_TEXT)])
        route = sections[0][0].route
        if name.startswith("read-"):
            insert = next(i for i, c in enumerate(sections[0]) if c.id == "C03-select")
            sections[0][insert:insert] = [
                plan.Case("C02-scalars", route, "scalar", dict(text="", n=0, flag=False),
                          public(route, [dict(value_text="", n=0, flag_value=0)]), plan.SEED),
                plan.Case("C02-quoted", route, "quoted", {"n": 37},
                          public(route, [{"a`/*skip*/1": 37, "quoted": "it's /*no*/1"}]), plan.SEED)]
        if name.startswith("crud-"):
            section = next(s for s in sections if s[-1].id == "C04-update")
            section.append(plan.Case("C04-same", route, "update_one", dict(id=10, label="更新"),
                                     public(route, {} if route == "child" else {"rowsAffected": 0}),
                                     dict(section[-1].state), [("update_one", 0)] if route == "child" else []))
        if name == "limit-row":
            sections[0].insert(0, plan.Case("C08-row-under", "direct", "limit_ids", {"ids": []}, None, plan.SEED))
        if name == "limit-byte":
            sections[0].insert(0, plan.Case("C08-byte-under", "direct", "short_row", {}, [{"k": 1}], plan.SEED))
        yield name, sections


def sql_call(op, case, sql):
    args = case.args
    params = []
    bound = sql[op]
    if op == "bind":
        bound = "SELECT CAST(? AS CHAR) AS `first_value`, CAST(? AS SIGNED) AS n, CAST(? AS CHAR) AS repeated"
        params = [BIND_TEXT, 37, BIND_TEXT]
    elif op == "nullable":
        bound, params = "SELECT CAST(? AS CHAR) AS item", [args.get("item")]
    elif op == "scalar":
        bound = "SELECT ? AS value_text, CAST(? AS SIGNED) AS n, CAST(? AS SIGNED) AS flag_value"
        params = [args["text"], args["n"], args["flag"]]
    elif op == "quoted":
        bound, params = "SELECT CAST(? AS SIGNED) AS `a``/*skip*/1`, 'it''s /*no*/1' AS quoted /* ordinary comment */ -- /*unused*/1", [37]
    elif op in ("pick", "limit_ids"):
        params = args["ids"]
        marks = ",".join("?" for _ in params) or "NULL"
        cols = "id,label" if op == "pick" else "id"
        bound = f"SELECT {cols} FROM items WHERE id IN ({marks}) ORDER BY id"
    elif op == "branch":
        bound = "SELECT id,label FROM items WHERE 1=1 " + (" AND id=? " if args else "") + " ORDER BY id"
        params = [args["wanted"]] if args else []
    elif op == "native":
        bound, params = "SELECT LPAD(CAST(? AS CHAR),3,'0') AS formatted", [2]
    elif op in ("insert_one", "second"):
        bound = "INSERT INTO items(id,label) VALUES (?,?)"
        params = [args["next"], args["after"]] if op == "second" else [args["id"], args["label"]]
    elif op == "update_one":
        bound, params = "UPDATE items SET label=? WHERE id=?", [args["label"], args["id"]]
    elif op == "delete_one":
        bound, params = "DELETE FROM items WHERE id=?", [args["id"]]
    method = "Exec" if op in ("insert_one", "second", "update_one", "delete_one") else "Query"
    num_type = "float64" if case.route == "direct" or op in ("pick", "limit_ids") else "int64"
    types = [{str:"string", int:num_type, bool:"bool", type(None):"<nil>"}[type(v)] for v in params]
    return dict(Method=method, SQL=bound, Args=params, Types=types)


def expected_trace(case, sql):
    calls, events = [], []
    if case.error != "input":
        ops = [case.op]
        if case.op in ("pair", "js_pair", "js_caught", "js_throw"):
            ops = ["insert_one"] if case.op == "js_throw" else ["insert_one", "second"]
        events.append("Begin")
        for op in ops:
            call = sql_call(op, case, sql)
            calls.append(call)
            events.append(call["Method"])
            if call["Method"] == "Query":
                events.append("Rows.Close")
            elif not (case.id == "C04-duplicate" or (op == "second" and case.error)):
                count = 0 if case.id in ("C04-same", "C04-update-zero", "C04-delete-zero") else 1
                events.append(f"RowsAffected({count})")
        events.append("Rollback" if case.error else "Commit")
    source_types = []
    if case.op == "types":
        # 列順はseed.sql。実MySQLのメタデータは実DB比較で採取する。
        source_types = ["[]uint8", "[]uint8", "<nil>", "int64", "int64", "[]uint8",
                        "float64", "[]uint8", "int64"] + ["[]uint8"] * 12
    return dict(Calls=calls, Events=events, SourceTypes=source_types, InUse=0)
