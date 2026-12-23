"""SQL Server対応前後のMySQL製品経路を一時SQLite・計測ドライバで比較する。"""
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

from mysql_plan import A, HERE, expected_trace, groups, plan, queries
import compare as a

ROOT = HERE.parents[1]
PREVIOUS = "5d22cd8acb277e114bec21e42552774a42fa5f47"


def git(*args):
    return subprocess.check_output(["git", *args], cwd=ROOT)


def verify_materials():
    # 各一覧の公開コミットでmain_test.goを照合する。他資材は現行ファイルも確認。
    paths = git("ls-tree", "-r", "--name-only", PREVIOUS, "tools").decode().splitlines()
    manifests = [p for p in paths if p.endswith("/assets.sha256")]
    total = 0
    for name in manifests:
        rev = git("log", "-1", "--format=%H", PREVIOUS, "--", name).decode().strip()
        manifest = git("show", rev+":"+name)
        a.require(manifest == (ROOT/name).read_bytes(), "受理済み一覧")
        for line in manifest.decode().splitlines():
            want, path = line.split("  ", 1)
            if name == "tools/sqlserver-t03/assets.sha256":
                path = "tools/"+path
            a.require(hashlib.sha256(git("show", rev+":"+path)).hexdigest() == want, "受理時の資材")
            if path != "main_test.go":
                a.require(a.a.digest(ROOT/path) == want, "既存資材")
            total += 1
    for rev, name in (("1803966", "tools/sqlserver-t13/assets.sha256"),
                      ("cb1deea", "tools/sqlserver-t13-postgres/live/assets.sha256")):
        for line in git("show", rev+":"+name).decode().splitlines():
            want, path = line.split("  ", 1)
            a.require(hashlib.sha256(git("show", rev+":"+path)).hexdigest() == want, "旧一覧の資材")
    manifest = HERE/"assets.sha256"
    files = [ROOT/"main_test.go", A/"assets.sha256", *(p for p in HERE.iterdir() if p.is_file() and p != manifest)]
    a.same(sorted(manifest.read_text().splitlines()),
           sorted(a.a.digest(p)+"  "+str(p.relative_to(ROOT)) for p in files), "C-1資材")
    return len(manifests), total, len(files)


def peer_binary(tmp, rev, version, race):
    src = tmp/version
    src.mkdir()
    for name in git("ls-tree", "-r", "--name-only", rev).decode().splitlines():
        if name in ("go.mod", "go.sum") or name.endswith(".go"):
            dest = src/name
            dest.parent.mkdir(parents=True, exist_ok=True)
            dest.write_bytes(git("show", rev+":"+name))
    test = src/"main_test.go"
    original = test.read_text()
    for imp in ('"database/sql/driver"', '"github.com/mattn/go-sqlite3"', 'mysqltest "github.com/go-sql-driver/mysql"'):
        if imp not in original:
            original = original.replace("import (", "import (\n\t"+imp, 1)
    source = (ROOT/"main_test.go").read_text()
    # AのURIとBの共通データ型・1行Rowsだけを借用する。製品ソースには重ねない。
    def between(start, end):
        return source[source.index(start):source.index(end, source.index(start))]
    common = between("func t13SQLiteURI(", "func TestT13SQLiteURI(")
    common += between("type t13PGCall struct", "type t13PGProbe struct")
    common += between("type t13PGRow struct", "func (c *t13PGConn) QueryContext")
    test.write_text(original+"\n"+common+between("// T13-Cオフライン計測。", "// T13-Cオフライン計測の末尾。"))
    binary = src/"peer.test"
    env = dict(os.environ, GOWORK="off", GOTOOLCHAIN="local", GOPROXY="off")
    subprocess.run(["go", "test", "-mod=readonly", *(["-race"] if race else []), "-c",
                    "-ldflags", "-X NyanQL.buildVersion="+version, "-o", binary, "."],
                   cwd=src, env=env, check=True, timeout=900)
    subprocess.run([binary, "-test.run=^TestT13MySQL(Config|HTTP|TraceGate)$", "-test.v"],
                   cwd=src, env={"HOME":str(src), "GORACE":"atexit_sleep_ms=0"}, check=True, timeout=40)
    wrapper = src/"stdio"
    wrapper.write_text("#!/bin/sh\nexport T13_MYSQL_PEER=offline GORACE=atexit_sleep_ms=0\nexec "+
                       shlex.quote(str(binary))+" '-test.run=^TestT13MySQLPeer$'\n")
    wrapper.chmod(0o700)
    return wrapper


@contextlib.contextmanager
def workspace(prefix="t13-mysql-"):
    work = Path(tempfile.mkdtemp(prefix=prefix)).resolve()
    try:
        yield work
    finally:
        first = sys.exc_info()[1]
        try:
            shutil.rmtree(work)
            a.require(not work.exists(), "専用領域の削除")
        except (OSError, a.a.Failure):
            if first is None:
                raise a.a.Failure("後始末未確認") from None
            print("後始末未確認", file=sys.stderr)


def fixture(work, group, sql):
    (work/"process").mkdir()
    defs = {}
    for key, statement in sql.items():
        (work/(key+".sql")).write_text(statement)
        defs[key] = dict(sql=[key+".sql"])
    defs.update(pair=dict(sql=["insert_one.sql", "second.sql"]), entry=dict(script="entry.js", paramCheck="input.js"),
                t13=dict(type="mcp", transport="stdio", tools=["entry"]))
    (work/"api.json").write_text(json.dumps(defs))
    shutil.copyfile(HERE/"entry.js", work/"entry.js")
    shutil.copyfile(A/"input.js", work/"input.js")
    cfg = dict(DBType="mysql", DBName="c_fixture", DBHost="127.0.0.1", DBPort="55432", DBUser="c_product",
               DBPassword="", MaxOpenConnections=1, MaxIdleConnections=1, log=dict(Level="debug", EnableLogging=False))
    if group in ("limit-row", "limit-byte"):
        cfg["sqlResultLimits"] = {"maxRows":1} if group == "limit-row" else {"maxBytes":10}
    (work/"config.json").write_text(json.dumps(cfg))
    with contextlib.closing(sqlite3.connect(work/"fixture.db")) as con:
        con.execute("CREATE TABLE items(id INTEGER PRIMARY KEY,label TEXT NOT NULL)")
        con.executemany("INSERT INTO items VALUES (?,?)", plan.SEED.items())
        con.commit()


def group_run(peer, version, group, sections, stats):
    facts = []
    sql = queries()
    with workspace() as work:
        fixture(work, group, sql)
        for section in sections:
            expected = [expected_trace(c, sql) for c in section]
            (work/"expected.json").write_text(json.dumps(expected))
            item = {"cases":[]}
            try:
                a.session(peer, work, "sqlite", version, section, item)
            except (Exception, KeyboardInterrupt) as exc:
                steps = item["cases"]
                step = steps[-1] if steps else {}
                print(version, group, step.get("case", "初期化"), a.t12.t11.t05.failure(exc),
                      step.get("send_state", "未送信"), "応答", step.get("received", False),
                      "回収", item.get("reaped", False), file=sys.stderr)
                raise
            a.require(item["initialized"] and item["eof"] and item["reaped"] and item["exit"] == 0
                      and not item["forced"], "製品終了")
            trace_path = work/"trace.json"
            trace = json.loads(trace_path.read_text())
            a.same(trace, expected, "要求別SQL・引数・Tx・解放")
            trace_path.unlink()
            stats["起動"] += 1
            for c, step, record in zip(section, item["cases"], trace, strict=True):
                a.require(step["received"] and step["send_state"] == "送信済み", "要求と応答")
                facts.append((step, record))
                stats[c.id[:3]] += 1
                stats["期待拒否" if c.error else "正常"] += 1
                stats["回復"] += "recover" in c.id
                stats["確定行照合"] += 1
                stats.update(record["Events"])
    return facts


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--race", action="store_true")
    opts = parser.parse_args()
    print("旧一覧・エントリー・現行資材", verify_materials(), flush=True)
    baseline = {}
    with workspace("t13-c-build-") as tmp:
        for rev, v in ((a.BASE, "v1.0.25"), (a.PRODUCT, "sqlserver-test-efb9386")):
            peer = peer_binary(tmp, rev, v, opts.race)
            stats = collections.Counter()
            for group, sections in groups():
                actual = group_run(peer, v, group, sections, stats)
                if rev == a.BASE:
                    baseline[group] = actual
                else:
                    a.same(actual, baseline[group], "版間比較")
            fixed = {"起動": 23, "正常": 67, "期待拒否": 9, "回復": 9, "確定行照合": 76,
                     "C01": 4, "C02": 22, "C03": 12, "C04": 16, "C05": 2, "C06": 10, "C07": 2, "C08": 8,
                     "Query": 49, "Rows.Close": 49, "Exec": 31, "RowsAffected(1)": 20, "RowsAffected(0)": 6,
                     "Begin": 75, "Commit": 67, "Rollback": 8}
            a.same(dict(stats), fixed, "版別の固定件数")
            print(v, dict(stats), flush=True)


if __name__ == "__main__":
    main()
