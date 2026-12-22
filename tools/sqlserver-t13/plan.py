"""版間で共用する固定ケース。期待行集合は製品の返却値から生成しない。"""
from dataclasses import dataclass, field

SEED = {1: "日本語", 2: "山田"}
ENGINE = {"sqlite": "3.50.3", "duckdb": "v1.4.2"}


def rows(state):
    return [{"id": n, "label": state[n]} for n in sorted(state)]


def types_row(db):
    return dict(unicode_text="猫🌸", missing=None, empty_text="", zero_n=0, flag=True,
                whole=9007199254740991, fraction=1.25,
                precise=1.25 if db == "sqlite" else {"Width": 8, "Scale": 2, "Value": 125},
                stamp="2026-01-02T03:04:05Z", date_text="2026-01-02 03:04:05",
                ordinary="ab", empty_blob="", object_blob={"x": 1}, array_blob=[1],
                null_blob=None, broken_blob="{bad", object_text='{"x":1}', array_text="[1]", null_text="null")


@dataclass
class Case:
    id: str
    route: str
    op: str
    args: dict
    want: object
    state: dict
    counts: list = field(default_factory=list)  # 子SQL APIの成功Exec（順序付き）
    markers: list = field(default_factory=list)
    error: str = ""


def groups(db):
    """各群は独立した新規ファイル。同じ群の節の間はEOFと独立再読取りを挟む。"""
    base = rows(SEED)
    quote = "O'Brien・日本語 SELECT '猫'"
    reads = [
        ("A01-version", "engine", {}, [{"engine": ENGINE[db]}]),
        ("A02-bind", "bind", {"n": 37, "text": quote}, [{"first_value": quote, "n": 37, "repeated": quote}]),
        ("A02-null", "nullable", {"item": None}, [{"item": None}]),
        ("A02-missing", "nullable", {}, [{"item": None}]),
        ("A02-empty", "pick", {"ids": []}, []),
        ("A02-one", "pick", {"ids": [2]}, base[1:]),
        ("A02-many", "pick", {"ids": [2, 1]}, base),
        ("A02-repeat", "pick", {"ids": [2, 2]}, base[1:]),
        ("A02-if", "branch", {"wanted": 1}, base[:1]),
        ("A02-omit", "branch", {}, base),
        ("A03-select", "all_rows", {}, base),
        ("A03-join", "joined", {}, [{"id": 1, "label": "山田"}, {"id": 2, "label": "日本語"}]),
        ("A03-aggregate", "aggregate", {}, [{"total": 2, "sum_id": 3}]),
        ("A03-subquery", "subquery", {}, [{"label": "山田"}]),
        ("A03-cte", "cte", {}, [{"id": 2}]),
        ("A03-native", "native", {}, [{"formatted": "002"}]),
        ("A05-types", "types", {}, [types_row(db)])]
    for route in ("child", "direct"):
        def value(data):
            if route == "child":
                return {"success": True, "status": 200, "result": data}
            return data
        yield "read-" + route, [[Case(name, route, op, args, value(None if route == "direct" and data == [] else data), SEED)
                                 for name, op, args, data in reads]]
        state = dict(SEED)
        sections = []
        for name, op, args, count in [
            ("insert", "insert_one", {"id": 10, "label": "追加"}, 1),
            ("update", "update_one", {"id": 10, "label": "更新"}, 1),
            ("update-zero", "update_one", {"id": 90, "label": "対象外"}, 0),
            ("duplicate", "insert_one", {"id": 1, "label": "違反"}, None),
            ("recover", "insert_one", {"id": 11, "label": "回復"}, 1),
            ("delete", "delete_one", {"id": 10}, 1),
            ("delete-zero", "delete_one", {"id": 90}, 0)]:
            if count == 1:
                if op == "delete_one":
                    del state[10]
                else:
                    state[args["id"]] = args["label"]
            wanted = value({} if route == "child" else {"rowsAffected": count})
            case = Case("A04-" + name, route, op, args, wanted, state.copy())
            if count is None:
                case.error, case.markers = "db", ["t13-duplicate-" + db]
            elif route == "child":
                case.counts = [(op, count)]
            if name == "recover":
                sections[-1].append(case)
            else:
                sections.append([case])
        # 再起動後も製品自身が前回の確定行を取得できることを確認。
        sections[1].insert(0, Case("A01-reopen", route, "all_rows", {}, value(rows(sections[0][0].state)),
                                    sections[0][0].state))
        yield "crud-" + route, sections

    for name, route, op, rejected, markers in [
        ("multi-commit", "child", "pair", False, []),
        ("multi-rollback", "child", "pair", True, ["t13-duplicate-" + db]),
        ("js-commit", "direct", "js_pair", False, ["t13-first-one"]),
        ("js-rollback", "direct", "js_pair", True, ["t13-first-one", "t13-duplicate-" + db]),
        ("js-throw", "direct", "js_throw", True, ["t13-first-one", "t13-throw"]),
        ("js-caught", "direct", "js_caught", True, ["t13-first-one", "t13-duplicate-caught-" + db])]:
        state = SEED if rejected else {**SEED, 31: "先行", 32: "後続"}
        args = {"id": 31, "label": "先行", "next": 1 if rejected else 32, "after": "後続"}
        child_counts = [("insert_one", 1)]
        if not rejected:
            child_counts.append(("second", 1))
        want = {"success": True, "status": 200, "result": {}} if route == "child" else {"rowsAffected": 1}
        seq = [Case("A06-" + name, route, op, args, want, state,
                    child_counts if route == "child" else [], markers, "db" if rejected else "")]
        if rejected:
            seq.append(Case("A06-recover", "direct", "insert_one", {"id": 60, "label": "回復"},
                            {"rowsAffected": 1}, {**SEED, 60: "回復"}))
        yield name, [seq]
    yield "schema", [[Case("A07-reject", "direct", "all_rows", {}, None, SEED, error="input"),
                      Case("A07-recover", "direct", "all_rows", {}, base, SEED)]]

    for mode in ("row", "byte"):
        single = Case("A08-" + mode + "-exact", "direct", "limit_ids", {"ids": [1]}, [{"id": 1}], SEED)
        over = Case("A08-" + mode + "-over", "direct", "limit_ids", {"ids": [1, 2]}, None, SEED,
                    markers=["t13-" + mode + "-limit"], error="limit")
        recovery = Case("A08-" + mode + "-recover", "direct", "limit_ids", {"ids": [2]}, [{"id": 2}], SEED)
        yield "limit-" + mode, [[single, over, recovery]]
