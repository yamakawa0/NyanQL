"""合成した19ケースを実OSパイプに流し、親が保存した結果と終了コードを読む。"""
import contextlib
import copy
import io
import json
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import projection as d

CASES = json.loads((d.HERE / "cases.json").read_bytes())
SCHEMAS = json.loads((d.HERE / "schemas.json").read_bytes())
ROUTES = ["HTTP", "JSON-RPC", "内部API", "nyanCallMe", "nyanRunSQL",
          "MCP HTTP/via_api", "MCP HTTP/via_sql", "MCP stdio/via_api", "MCP stdio/via_sql"]


def measurement(value, go_type):
    return dict(Value=value, Known=True, GoType=go_type)


def trace():
    identity = dict(DBMatch=True, LoginMatch=True, ProductMatch=True, SPID=51, Encryption="未観測",
                    Version="17.0.5065.9", Edition="Standard Developer Edition (64-bit)", Compatibility=170)
    events = [("phase", "接続・照合"), ("observer", identity), ("product", dict(identity, SPID=52))]
    for c in CASES:
        api, cid = c["api"], c["id"]
        names = [n or "" for n in c["columns"]]
        columns = [dict(Position=i, Name=n, DBType="INT", ScanType="int64", Nullable=None, Length=None,
                        Precision=None, Scale=None) for i, n in enumerate(names, 1)]
        raw = dict(RowsErr="正常", Close="正常", ExtraRow=False, ExtraSet=False, Columns=columns,
                   Rows=[[measurement(n, "<nil>" if n is None else "int64") for n in row] for row in c["rows"]])
        rows = [dict(zip(names, values)) for values in c["rows"]]
        # 固定された模擬列名による所見。実行器の再計算関数は使用しない。
        lost = [1] if cid in ("array_a-1_2_3", "array_b-1_2_3", "same_name-control", "expressions-control") else None
        sql_match = cid not in ("array_a-1_2", "array_a-1_2_3", "array_b-1_2", "array_b-1_2_3")
        schema = SCHEMAS["api"][api]
        sql = SCHEMAS["outputs"][schema["output"]]
        findings = ["同名列による値欠落"] if lost else []
        routes = []
        for route in ROUTES:
            output = sql if route in ("HTTP", "内部API") else SCHEMAS["mcp_output"] if route.startswith("MCP") else None
            match = sql_match if route in ("HTTP", "内部API") else output is not None
            if output and not match:
                findings.append(route + "出力スキーマ不適合")
            direct = route in ("nyanRunSQL", "MCP HTTP/via_sql", "MCP stdio/via_sql")
            routes.append(dict(Name=route, Rows=None if not rows and direct else copy.deepcopy(rows),
                               ConfirmedLostPositions=copy.deepcopy(lost), ShapeMatch=True, ValuesMatch=True,
                               SchemaChecked=output is not None, SchemaMatch=match, OutputSchema=output))
        case = dict(Case={k: c[v] for k, v in (("ID","id"), ("API","api"), ("Params","params"), ("Query","query"),
                                               ("Args","args"), ("Columns","columns"), ("Rows","rows"))},
                    Raw=raw, Prepared=c["query"], Arguments=[measurement(n, "float64") for n in c["args"]],
                    InputSchema=SCHEMAS["inputs"][schema["input"]], OutputSchema=sql, InputMatch=True,
                    Comparison=dict(ColumnCount=True, Aliases=True, RowCount=True, PositionValues=True,
                                    DuplicateNames=bool(lost), EarlierSameNamePositions=lost),
                    Findings=findings or None, Routes=routes)
        events.extend([("begin", cid), ("case", case)])
    events.extend([("finished", 19), ("observer_closed", True), ("pool", True)])
    # JSONの実記録と同様、ケース・経路をまたいで可変オブジェクトを共有しない。
    return json.loads(json.dumps([dict(kind=k, data=v) for k, v in events]))


def case_record(events, cid):
    return next(e["data"] for e in events if e["kind"] == "case" and e["data"]["Case"]["ID"] == cid)


def changed(label, mutate):
    events = trace()
    mutate(events)
    return label, events


def review_cases():
    def routes(events):
        return (r for e in events if e["kind"] == "case" for r in e["data"]["Routes"])

    def remove_rows(events):
        for r in routes(events):
            del r["Rows"]

    def clear_loss(events):
        c = case_record(events, "same_name-control")
        c["Comparison"].update(DuplicateNames=False, EarlierSameNamePositions=None)
        c["Findings"] = None
        for r in c["Routes"]:
            r["ConfirmedLostPositions"] = None

    def minimal(events):
        for r in routes(events):
            for key in r.keys() - {"Name", "ShapeMatch", "ValuesMatch"}:
                del r[key]

    def delete_fields(obj, *keys):
        for key in keys:
            del obj[key]

    def same(events):
        return case_record(events, "same_name-control")

    yield changed("Rows全欠落", remove_rows)
    yield changed("同名HTTP値", lambda e: same(e)["Routes"][0]["Rows"][0].update(actual=11))
    yield changed("欠落記録消去", clear_loss)
    yield changed("適合判定反転", lambda e: case_record(e, "array_a-1_2")["Routes"][0].update(SchemaMatch=True))
    yield changed("0行の経路", lambda e: case_record(e, "array_b-empty")["Routes"][7].update(Rows=None))
    yield changed("変換SQL・引数欠落", lambda e: delete_fields(same(e), "Prepared", "Arguments"))
    yield changed("列型欠落", lambda e: delete_fields(same(e)["Raw"]["Columns"][0], "DBType", "ScanType"))
    yield changed("公開定義欠落", lambda e: delete_fields(same(e), "InputSchema", "OutputSchema"))
    yield changed("MCP公開定義", lambda e: same(e)["Routes"][-1].update(OutputSchema=None, SchemaChecked=False))
    yield changed("引数のGo型", lambda e: case_record(e, "array_a-1")["Arguments"][0].update(GoType="int64"))
    yield changed("最小記録", minimal)
    for i, name in enumerate(ROUTES):
        yield changed(name + "返却行", lambda e: same(e)["Routes"][i].update(Rows=[{"actual": 11}]))
        yield changed(name + "欠落位置", lambda e: same(e)["Routes"][i].update(ConfirmedLostPositions=[2]))


def pipe_run(events, *, teardown=None, child_exit=0, trailer=b"", timeout=False):
    # ビルド時に合成送信子だけを作る。liveの環境・資格情報確認はすべて模擬する。
    directory = tempfile.TemporaryDirectory
    with directory() as tmp, contextlib.ExitStack() as mocks:
        root = Path(tmp)
        wire = root / "events"
        wire.write_bytes(b"".join(d.PREFIX + json.dumps(e, ensure_ascii=False).encode() + b"\n" for e in events) + trailer)

        def build(args, **_):
            binary = Path(args[args.index("-o") + 1])
            source = ("#!" + sys.executable + "\nimport sys,time\nfrom pathlib import Path\n"
                      "sys.stdin.buffer.read()\nsys.stdout.buffer.write(Path(" + repr(str(wire)) +
                      ").read_bytes())\nsys.stdout.buffer.flush()\n")
            binary.write_text(source + ("time.sleep(30)\n" if timeout else "") + "sys.exit(" + str(child_exit) + ")\n")
            binary.chmod(0o700)

        @contextlib.contextmanager
        def work(**kwargs):
            with directory(dir=root, **kwargs) as path:
                yield path
            if teardown:
                raise teardown()

        if timeout:
            collect = d.collect
            mocks.enter_context(patch.object(d, "collect", side_effect=lambda *args: collect(*args[:-1], .6)))
        for obj, key, kw in [(d, "verify", {"return_value":{}}), (d.t11, "live_environment", {}),
                             (d.b, "ROOT", {"new":root}), (d.b, "read_password", {"return_value":"private-example"}),
                             (d.platform, "system", {"return_value":"Darwin"}),
                             (d.platform, "machine", {"return_value":"arm64"}),
                             (d.subprocess, "run", {"side_effect":build}),
                             (d.tempfile, "TemporaryDirectory", {"side_effect":work})]:
            mocks.enter_context(patch.object(obj, key, **kw))
        terminal = io.StringIO()
        with contextlib.redirect_stdout(terminal), contextlib.redirect_stderr(terminal):
            code = d.live("a" * 40)
        path, = root.glob("t12-d-projection-*/result.json")
        saved = path.read_text()
        assert "private-example" not in saved + terminal.getvalue()
        return code, json.loads(saved)


class ReviewTests(unittest.TestCase):
    def test_complete(self):
        code, r = pipe_run(trace())
        self.assertEqual((code, r["status"], r["privacy"], r["cleanup"]), (0, "調査完了", "PASS", "確認済み"))
        self.assertNotIn("reason", r)
        self.assertEqual(len(r["events"]), 44)
        self.assertEqual(sum(bool(e["data"]["Findings"]) for e in r["events"] if e["kind"] == "case"), 6)

    def test_reviewed_mutations(self):
        for label, events in review_cases():
            with self.subTest(label=label):
                code, r = pipe_run(events)
                self.assertEqual((code, r["status"], r["cleanup"]), (1, "未完了", "確認済み"))
                self.assertIn("reason", r)

    def test_release_types_and_order(self):
        for idx in (-2, -1):
            for value in (1, 1.0, "true", None, False):
                with self.subTest(idx=idx, value=value):
                    events = trace()
                    events[idx]["data"] = value
                    code, r = pipe_run(events)
                    self.assertEqual((code, r["cleanup"]), (1, "未確認"))
            for mode in ("missing", "duplicate", "order", "data_missing"):
                events = trace()
                if mode == "missing":
                    del events[idx]
                elif mode == "duplicate":
                    events.insert(3, events[idx])
                elif mode == "order":
                    events[-2:] = events[-2:][::-1]
                else:
                    del events[idx]["data"]
                with self.subTest(idx=idx, mode=mode):
                    code, r = pipe_run(events)
                    self.assertEqual((code, r["cleanup"]), (1, "未確認"))
                    if mode == "data_missing":
                        self.assertTrue(r["observations_complete"])

        events = trace()
        for e in events[-2:]:
            e["data"] = 1.0
        code, r = pipe_run(events)
        self.assertEqual((code, r["cleanup"]), (1, "未確認"))

    def test_teardown(self):
        for exc, reason in [(OSError, "一時資材終了処理の異常"), (KeyboardInterrupt, "中断")]:
            with self.subTest(exc=exc):
                code, r = pipe_run(trace(), teardown=exc)
                self.assertEqual((code, r["status"], r["cleanup"]), (1, "未完了", "未確認"))
                self.assertTrue(r["fixtures_removed"] and r["reaped"] and r["observations_complete"])
                self.assertEqual(len(r["events"]), 44)
                self.assertEqual((r["reason"], r["cleanup_failure"]), (reason, reason))

    def test_case_content(self):
        def change(path, value, cid="array_a-1"):
            e = trace()
            obj = case_record(e, cid)
            for k in path[:-1]:
                obj = obj[k]
            obj[path[-1]] = value
            return e

        for path, value in [
            (("Case", "ID"), "wrong"), (("Case", "API"), "in_only"), (("Case", "Params", "v"), [True]),
            (("Case", "Query"), "SELECT 2;"), (("Case", "Args"), [False]), (("Case", "Columns"), []),
            (("Case", "Rows"), []), (("Prepared",), "SELECT NULL AS actual;"), (("Arguments",), []),
            (("Arguments", 0, "Value"), True), (("Arguments", 0, "Known"), 1),
            (("Raw", "Columns", 0, "Position"), True), (("Raw", "Columns", 0, "Position"), 2),
            (("Raw", "Columns", 0, "Name"), "other"), (("Raw", "Columns"), []),
            (("Raw", "Columns", 0, "Nullable"), 0), (("Raw", "Columns", 0, "Length"), True),
            (("Raw", "Columns", 0, "Precision"), 12), (("Raw", "Columns", 0, "DBType"), None),
            (("Raw", "Rows"), []), (("Raw", "Rows"), [[]]), (("Raw", "Rows", 0, 0, "Value"), None),
            (("Raw", "Rows", 0, 0, "GoType"), "string"), (("Raw", "Rows", 0, 0, "Known"), False),
            (("Raw", "ExtraSet"), 0), (("Raw", "Close"), "未確認"),
            (("InputMatch",), 1), (("InputSchema", "required"), []), (("OutputSchema", "type"), "string"),
            (("Routes", 0, "SchemaChecked"), 1), (("Routes", 1, "SchemaMatch"), True),
            (("Routes", 8, "OutputSchema"), {}), (("Findings",), []),
            (("Routes", 0, "Rows"), [{"actual":True}]), (("Routes", 0, "ConfirmedLostPositions"), []),
        ]:
            with self.subTest(path=path):
                self.assertFalse(d.completed(change(path, value), CASES))

        for path in (("Comparison", "EarlierSameNamePositions"), ("Routes", 1, "ConfirmedLostPositions")):
            self.assertFalse(d.completed(change(path, [1.0], "same_name-control"), CASES))
        self.assertFalse(d.completed(change(("Raw", "Rows", 0, 0, "GoType"), "int64", "array_a-empty"), CASES))
        self.assertFalse(d.completed(change(("Raw", "Rows", 0, 0, "Value"), 0, "array_a-empty"), CASES))

        # SQL Serverが別の未命名列名・メタデータを返し、全列を保持できた場合の合成対照。
        e = trace()
        c = case_record(e, "expressions-control")
        col = c["Raw"]["Columns"][0]
        col.update(Name="expression1", DBType="FLOAT", ScanType="float64", Nullable=False,
                   Length=8, Precision=12, Scale=3)
        c["Raw"]["Rows"][0][0]["GoType"] = "float64"
        c["Comparison"].update(DuplicateNames=False, EarlierSameNamePositions=None)
        c["Findings"] = None
        for r in c["Routes"]:
            r.update(Rows=[{"expression1":11, "":22}], ConfirmedLostPositions=None)
        c["Prepared"] = c["Prepared"].replace("SELECT ", "SELECT\n   ")
        self.assertTrue(d.completed(e, CASES))

    def test_bindings_mode(self):
        events = trace()[3:-3]
        for e in events[1::2]:
            c = e["data"]
            c["ProbeBindings"] = [dict(Route=n, Arguments=copy.deepcopy(c["Arguments"]))
                                  for n in ["位置観測", *ROUTES]]
        self.assertTrue(d.cases_complete(events, CASES, offline=True))
        self.assertFalse(d.cases_complete(events, CASES))
        c = case_record(events, "array_a-1")
        c["ProbeBindings"][0]["Arguments"][0]["GoType"] = "bool"
        self.assertFalse(d.cases_complete(events, CASES, offline=True))
        del c["ProbeBindings"]
        self.assertFalse(d.cases_complete(events, CASES, offline=True))

    def test_child_failures(self):
        for kwargs, reason in [({"child_exit": 3}, "子プロセス異常終了"),
                               ({"trailer": b'T12D_RECORD {"kind"'}, "出力の途中終了"), ({"timeout":True}, "期限超過")]:
            with self.subTest(reason=reason):
                code, r = pipe_run(trace(), **kwargs)
                self.assertEqual((code, r["status"], r["reason"]), (1, "未完了", reason))
                self.assertTrue(r["reaped"])
                self.assertEqual(len(r["events"]), 44)
        for exc in (OSError, KeyboardInterrupt):
            events = trace()[:5] + [{"kind":"failure","data":"Scan"}, {"kind":"failure","data":"ケース期限"}] + trace()[-2:]
            code, r = pipe_run(events, teardown=exc, child_exit=1)
            self.assertEqual((code, r["reason"], r["first_failure"], r["cleanup"]), (1, "Scan", "Scan", "未確認"))
            self.assertIn("cleanup_failure", r)
            self.assertEqual(r["events"], events)

    def test_report_privacy(self):
        for trailer in [b"private-example\n", b'T12D_RECORD {"kind":"failure","data":"pri\\u0076ate-example"}\n']:
            code, r = pipe_run(trace(), trailer=trailer)
            self.assertEqual((code, r["reason"], r["events"], r["privacy"]), (1, "privacy", [], "FAIL"))
