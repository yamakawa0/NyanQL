"""固定ケース、製品用SQL・設定、および独立観測の比較形式。"""
import hashlib
import json
import shutil
import subprocess
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
sys.path.insert(0, str(HERE.parent / "sqlserver-t09"))
import t09
from fixtures import table as t09_table

a, b, t05, require = t09.a, t09.b, t09.t05, t09.require
COLUMNS = json.loads((HERE / "observer/columns.json").read_text())
CASES = json.loads((HERE / "cases.json").read_text())
FIELDS = {"save": {"case_key": 0, "column": "", "payload": ""}, "read": {"case_key": 0, "column": ""}}
BASE = "de52f687e5fd0c18f6a33af3c7131239b1215e25"


def expand(value):
    if not isinstance(value, dict):
        return value
    length = value["length"]
    first, fill, middle, last = value["marks"]
    return first + fill * (length // 2 - 1) + middle + fill * (length - length // 2 - 2) + last


def expected(case, live):
    return expand(case["expected"] if live else case.get("sqlite", case["expected"]))


def verify():
    inherited = t05.verify()
    # T09の一覧は当時のmain_test.go全体を固定。他の参照ファイルは現物を確認する。
    prior = HERE.parent / "sqlserver-t09/assets.sha256"
    require(a.digest(prior) == "05cb781e266cd3c576ae570ec76d5404729b68fd04272302044fb5d213ed3e2d", "T09一覧")
    for line in prior.read_text().splitlines():
        digest, name = line.split("  ", 1)
        if name == "main_test.go":
            historical = subprocess.check_output(["git", "show", BASE + ":main_test.go"], cwd=ROOT)
            require(hashlib.sha256(historical).hexdigest() == digest, "受理時のT09本体試験")
        else:
            require(a.digest(ROOT / name) == digest, "T09参照資材")
    manifest = HERE / "assets.sha256"
    entries = dict((n, h) for h, n in (l.split("  ", 1) for l in manifest.read_text().splitlines()))
    files = [p for p in HERE.rglob("*") if p.is_file() and p != manifest and "__pycache__" not in p.parts]
    files.extend([prior, ROOT / "main_test.go"])
    require({str(p.relative_to(ROOT)): a.digest(p) for p in files} == entries, "T10資材一覧")
    return dict(inherited, t09_manifest=a.digest(prior), t10_manifest=a.digest(manifest))


def table(token, live):
    return t09_table(token, live).replace("_t09_", "_t10_")


def sqlite_type(col):
    return {"b": "BOOLEAN", "n": "INTEGER"}.get(col, "TEXT")


def queries(work, token, live, owner=None):
    name = table(token, live)
    require(owner is None or type(owner) is int and owner != 0 and -2**31 <= owner < 2**31, "所有ID")
    for op in FIELDS:
        for col, decl in COLUMNS.items():
            if live:
                sql = (HERE / (op + ".sql")).read_text().replace("T10_TABLE", name).replace("T10_COLUMN", col)
                sql = sql.replace("T10_TYPE", decl).replace("T10_OWNER", str(owner) if owner is not None else "NULL")
            elif op == "save":
                sql = f"INSERT INTO [{name}](case_key,[{col}]) VALUES(/*case_key*/0,/*value*/'x');"
            else:
                sql = f"SELECT case_key,[{col}] AS cell FROM [{name}] WHERE case_key=/*case_key*/0;"
            (work / f"{op}_{col}.sql").write_text(sql)


def fixtures(work, token, live):
    queries(work, token, live)
    api = {}
    names = []
    kinds = {col: {"n": "number", "b": "boolean"}.get(col, "string") for col in COLUMNS}
    for op, fields in FIELDS.items():
        for col in COLUMNS:
            api[op + "_" + col] = {"sql": [op + "_" + col + ".sql"]}
        for route in ("a", "b"):
            tool = route + "_" + op
            filename = tool + ".js"
            (work / filename).write_text("const nyanAcceptedParams = " + json.dumps(fields) + ";\n" +
                    (HERE / "route.js").read_text() + f'\nrunCase("{route}","{op}",nyanAllParams,{json.dumps(kinds)});\n')
            api[tool] = {"script": filename}
            names.append(tool)
    cfg = dict(MaxOpenConnections=1, MaxIdleConnections=1, log={"EnableLogging": False, "Level": "info"})
    if live:
        for n in ("connection-info.js", "connection-info.sql", "encryption.sql"):
            shutil.copyfile(a.T01 / n, work / n)
        names.append(t05.t03.IDENTITY)
        api[t05.t03.IDENTITY] = {"script": "connection-info.js"}
        cfg.update(DBType="sqlserver", DBHost="127.0.0.1", DBPort="11433", DBName=b.DB, DBUser=t05.t03.LOGIN,
                   DBPasswordEnv=b.PASSWORD, DBCAFile=str(t05.CA), DBTrustServerCertificate=False)
    else:
        cfg.update(DBType="sqlite", DBName=str(work / "offline.sqlite"))
    api["t10"] = {"type": "mcp", "transport": "stdio", "tools": names}
    (work / "config.json").write_text(json.dumps(cfg))
    (work / "api.json").write_text(json.dumps(api))
    return names


def db_text(col, value, live):
    """日時の観測表現は小数部9桁。公開JSONのscaleとは独立に照合する。"""
    if value is None:
        return None
    if type(value) is bool:
        return "1" if value else "0"
    if live and COLUMNS[col].startswith(("TIME", "DATETIME", "SMALLDATETIME")):
        offset = ""
        if COLUMNS[col].startswith("DATETIMEOFFSET"):
            value, offset = value[:-6], value[-6:]
        base, _, fraction = value.partition(".")
        return base + "." + fraction.ljust(9, "0") + offset
    return str(value)


def fingerprint(rows):
    # 行は主キー昇順。列順はcase_key、続いて固定列名の辞書順。NULLと空を別符号にする。
    h = hashlib.sha256()
    for row in rows:
        for cell in row:
            if cell is None:
                h.update(b"N")
            else:
                buf = str(cell).encode("utf-8")
                h.update(b"V" + len(buf).to_bytes(4, "big") + buf)
    return len(rows), h.hexdigest()


def known_row(key, case, live):
    return [key, *(db_text(col, expected(case, live), live) if col == case["column"] else None
                   for col in sorted(COLUMNS))]
