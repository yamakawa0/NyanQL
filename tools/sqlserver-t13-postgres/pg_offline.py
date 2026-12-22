"""T13-B-1。Gitの2版の製品処理をstdioで駆動する。DBドライバは専用のローカル計測器だけ。"""
import argparse
import collections
import contextlib
import hashlib
import json
import os
from pathlib import Path
import shlex
import shutil
import sqlite3
import subprocess
import sys
import tempfile

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
A = HERE.parent / "sqlserver-t13"
sys.path.insert(0, str(A))
import compare as a
import plan

# 版・PIDは合成値。実DB実施時は管理側で先に確定したクラスタ・版と各接続の実測PIDを照合する。
IDENTITY = dict(db="t13_fixture", role="t13_product", version=140012, cluster="t13_offline",
                pid=41, local_socket=True)
TYPES = dict(unicode_text="猫🌸", empty_text="", missing=None, n=-2, whole=9007199254740991,
             amount="1.2500", flag=True, stamp="2026-01-02T03:04:05Z", zoned="2026-01-02T03:04:05Z",
             ordinary="ab", json_bytes={"k": 1}, json_text='{"k":1}', doc=[1], docb={"k": 1})


def check_identity(product, observer, expected):
    for row, role in ((product, expected["role"]), (observer, "t13_observe")):
        a.require(type(row) is dict and type(row.get("pid")) is int and row["pid"] > 0, "接続PID")
        a.same(row, {**expected, "role": role, "pid": row["pid"]}, "接続先の照合")
    a.require(product["pid"] != observer["pid"], "観測接続の独立性")


def queries():
    shared = json.loads((A / "sql.json").read_text())
    return {**shared, **json.loads((HERE / "postgres.json").read_text())}


def cases():
    # Aの共有ケースは順序・期待値を再利用。PostgreSQL固有の入力・原因・列はここで固定。
    for group, sections in plan.groups("sqlite"):
        for section in sections:
            for case in section:
                case.id = "B" + case.id[1:]
                case.markers = [m.replace("-sqlite", "-postgres") for m in case.markers]
                if case.op in ("types", "engine"):
                    data = [TYPES if case.op == "types" else IDENTITY]
                    case.want = data if case.route == "direct" else dict(success=True, status=200, result=data)
                if case.op == "native":
                    case.args = {"n": 2}
        if group.startswith("crud-"):
            route = sections[0][0].route
            args = dict(id=12, label="返却")
            data = [args]
            sections[-1].append(plan.Case("B04-returning", route, "returning", args,
                data if route == "direct" else dict(success=True, status=200, result=data),
                {**sections[-1][-1].state, 12: "返却"}))
        yield group, sections


def expected_calls(case, sql):
    """製品の変換器から独立した期待SQLと別引数。計測位置はdatabase/sqlのdriver境界。"""
    if case.error == "input":
        return []
    op, args = case.op, case.args
    statements = [op]
    if op in ("pair", "js_pair", "js_caught", "js_throw"):
        statements = ["insert_one"] if op == "js_throw" else ["insert_one", "second"]
    calls = []
    for name in statements:
        source = sql[name]
        params = []
        if name == "bind":
            bound = "SELECT CAST($1 AS text) AS first_value, CAST($2 AS integer) AS n, CAST($3 AS text) AS repeated"
            params = [args["text"], args["n"], args["text"]]
        elif name == "nullable":
            bound, params = "SELECT CAST($1 AS VARCHAR) AS item", [args.get("item")]
        elif name in ("pick", "limit_ids"):
            params = args["ids"]
            marks = ",".join("$" + str(i + 1) for i in range(len(params))) or "NULL"
            bound = source.replace("/*ids*/1", marks)
        elif name == "branch":
            bound = "SELECT id,label FROM items WHERE 1=1 " + (" AND id=$1 " if args else "") + " ORDER BY id"
            params = [args["wanted"]] if args else []
        elif name == "native":
            bound, params = 'SELECT lpad(($1)::text,3,\'0\') AS "formatted"', [2]
        elif name in ("insert_one", "returning", "second"):
            bound = "INSERT INTO items(id,label) VALUES ($1,$2)"
            if name == "returning":
                bound += " RETURNING id,label"
            params = [args["next"], args["after"]] if name == "second" else [args["id"], args["label"]]
        elif name == "update_one":
            bound, params = "UPDATE items SET label=$1 WHERE id=$2", [args["label"], args["id"]]
        elif name == "delete_one":
            bound, params = "DELETE FROM items WHERE id=$1", [args["id"]]
        else:
            bound = source
        method = "Exec" if name in ("insert_one", "second", "update_one", "delete_one") else "Query"
        # Object.assignした子APIのスカラー整数と、元のMCP入力を使う直接経路・配列を区別する。
        integer_type = "float64" if case.route == "direct" or name in ("pick", "limit_ids") else "int64"
        types = [{int: integer_type, str: "string", type(None): "<nil>"}[type(v)] for v in params]
        calls.append(dict(Method=method, SQL=bound, Args=params, Types=types))
    return calls


def fixture(work, sql):
    (work / "process").mkdir()
    defs = {}
    for name, s in sql.items():
        (work / (name + ".sql")).write_text(s)
        defs[name] = {"sql": [name + ".sql"]}
    defs.update(pair={"sql": ["insert_one.sql", "second.sql"]},
                entry={"script": "entry.js", "paramCheck": "input.js"},
                t13={"type": "mcp", "transport": "stdio", "tools": ["entry"]})
    (work / "api.json").write_text(json.dumps(defs))
    shutil.copyfile(HERE / "entry.js", work / "entry.js")
    shutil.copyfile(A / "input.js", work / "input.js")
    with contextlib.closing(sqlite3.connect(work / "fixture.db")) as con:
        con.executescript("CREATE TABLE items(id INTEGER PRIMARY KEY,label TEXT NOT NULL);")
        con.executemany("INSERT INTO items VALUES (?,?)", plan.SEED.items())
        con.commit()


def inspect_calls(measured, planned):
    a.same(measured, planned, "SQLの方式・順序・引数")


@contextlib.contextmanager
def group_workspace():
    work = Path(tempfile.mkdtemp(prefix="t13-pg-offline-")).resolve()
    try:
        yield work
    finally:
        first = sys.exc_info()[1]
        try:
            shutil.rmtree(work)
            a.require(not work.exists(), "一時領域の削除")
        except (OSError, a.a.Failure):
            if first is None:
                raise a.a.Failure("一時領域の削除") from None
            print("後始末未確認（一時領域）", file=sys.stderr)


def group_run(peer, version, group, sections):
    sql = queries()
    result = []
    with group_workspace() as work:
        fixture(work, sql)
        cfg = dict(DBType="postgres", DBName="t13_fixture", DBUser="t13_product", DBHost="/tmp/t13-offline",
                   DBPort="55431", DBPassword="synthetic", log={"Level": "debug"})
        if group.startswith("limit-"):
            cfg["sqlResultLimits"] = {"maxRows": 1} if group == "limit-row" else {"maxBytes": 10}
        (work / "config.json").write_text(json.dumps(cfg))
        for section in sections:
            item = {"cases": []}
            # 第3引数は独立した行観測の方式。子の製品方言は常にpostgres。
            expected = [expected_calls(case, sql) for case in section]
            (work / "expected.json").write_text(json.dumps(expected))
            try:
                a.session(peer, work, "sqlite", version, section, item)
            except (Exception, KeyboardInterrupt) as exc:
                steps = item["cases"]
                last = steps[-1] if steps else {}
                reason = a.t12.t11.t05.failure(exc)
                print(version, group, last.get("case", "初期化"), reason,
                      last.get("send_state", "未送信"), "応答", last.get("received", False),
                      "回収", item.get("reaped", False), file=sys.stderr)
                raise
            a.require(item["initialized"] and item["eof"] and item["exit"] == 0 and
                      item["reaped"] and not item["forced"], "模擬製品の終了")
            steps = item["cases"]
            a.same([r["case"] for r in steps], [c.id for c in section], "要求順")
            a.require(all(r["received"] and r["send_state"] == "送信済み" for r in steps), "要求の送受信")
            planned = [call for batch in expected for call in batch]
            measured = json.loads((work / "trace.json").read_text())
            inspect_calls(measured, planned)
            (work / "trace.json").unlink()
            for case, step in zip(section, steps):
                if case.op == "engine":
                    body = step["observed"]["body"]["value"]
                    row, = body["result"] if case.route == "child" else body
                    check_identity(row, dict(IDENTITY, role="t13_observe", pid=42), IDENTITY)
            result.append((steps, measured))
    return result


def git(*args):
    return subprocess.check_output(["git", *args], cwd=ROOT)


def verify_materials():
    current = a.verify()
    rev = "1803966a6609eab2df0ef36c252b8699c413c1e0"
    manifest = git("show", rev + ":tools/sqlserver-t13/assets.sha256")
    digest = lambda b: hashlib.sha256(b).hexdigest()
    a.require(digest(manifest) == "6f27a99923e4ca9ae854066a76a211e43badf3bff8fba2c6b3cf2e0f0b48aa92", "受理済みA一覧")
    for line in manifest.decode().splitlines():
        expected, name = line.split("  ", 1)
        a.require(digest(git("show", rev + ":" + name)) == expected, "受理済みA資材")
        if name != "main_test.go":
            a.require(digest((ROOT / name).read_bytes()) == expected, "A資材の維持")
    own = HERE / "assets.sha256"
    files = [p for p in HERE.iterdir() if p.is_file() and p != own]
    files += [ROOT / "main_test.go", A / "assets.sha256"]
    a.same(sorted(digest(p.read_bytes()) + "  " + str(p.relative_to(ROOT)) for p in files),
           sorted(own.read_text().splitlines()), "B資材")
    return current, len(files)


def peer_binary(tmp, rev, label, race):
    """指定GitオブジェクトからGo製品・依存定義を取り出し、専用のテストだけを追加する。"""
    base = tmp / label
    base.mkdir()
    paths = git("ls-tree", "-r", "--name-only", rev).decode().splitlines()
    for name in paths:
        if name not in ("go.mod", "go.sum") and not name.endswith(".go"):
            continue
        path = base / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(git("show", rev + ":" + name))
    test = base / "main_test.go"
    s = test.read_text()
    for imp in ("database/sql/driver", "github.com/lib/pq", "github.com/mattn/go-sqlite3"):
        if '"' + imp + '"' not in s:
            s = s.replace("import (", 'import (\n\t"' + imp + '"', 1)
    source = (ROOT / "main_test.go").read_text()
    uri = "func t13SQLiteURI(" + source.split("func t13SQLiteURI(", 1)[1].split("\n}", 1)[0] + "\n}\n"
    block = source.split("// T13-Bオフライン計測。", 1)[1].split("// T13-Bオフライン計測の末尾。", 1)[0]
    test.write_text(s + "\n" + uri + "\n// T13-Bオフライン計測。" + block)
    binary = base / "peer.test"
    subprocess.run(["go", "test", "-mod=readonly", *(["-race"] if race else []), "-c",
                    "-ldflags", "-X NyanQL.buildVersion=" + label, "-o", binary, "."], cwd=base, env=dict(os.environ, GOWORK="off", GOTOOLCHAIN="local", GOPROXY="off"), check=True)
    subprocess.run([binary, "-test.run=^(TestT13PostgresHTTP|TestT13PostgresSocket)$", "-test.v"],
                   cwd=base, env={"HOME": str(base), "GORACE": "atexit_sleep_ms=0"}, check=True)
    wrapper = base / "stdio"
    wrapper.write_text("#!/bin/sh\nexport T13_PG_PEER=offline GORACE=atexit_sleep_ms=0\nexec " +
                       shlex.quote(str(binary)) + " '-test.run=^TestT13PostgresPeer$'\n")
    wrapper.chmod(0o700)
    return wrapper


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--race", action="store_true")
    opts = p.parse_args()
    verified, n = verify_materials()
    print("照合資材", verified, "B", n, flush=True)
    baseline = {}
    with tempfile.TemporaryDirectory(prefix="t13-pg-build-") as tmp:
        for rev, label in ((a.BASE, "baseline-offline"), (a.PRODUCT, "candidate-offline")):
            peer = peer_binary(Path(tmp), rev, label, opts.race)
            stats = collections.Counter()
            for group, sections in cases():
                facts = group_run(peer, label, group, sections)
                if label == "baseline-offline":
                    baseline[group] = facts
                else:
                    a.same(facts, baseline[group], "版間不一致")
                stats["起動"] += len(sections)
                for section, (_, trace) in zip(sections, facts):
                    for case in section:
                        stats["期待拒否" if case.error else "正常"] += 1
                        stats["回復"] += "recover" in case.id
                    stats.update(c["Method"] for c in trace)
            print(label, dict(stats), flush=True)


if __name__ == "__main__":
    main()
