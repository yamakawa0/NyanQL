"""固定資材の照合と、一回限りの製品作業ディレクトリ生成。"""
import json
import re
import shutil
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
sys.path.insert(0, str(HERE.parent / "sqlserver-t05"))
import t05

a, b, require = t05.a, t05.b, t05.require
CHECK = ROOT / "javascript/sqlserver/precise_check.js"
EXAMPLE = ROOT / "sql/sqlserver/precise_values.sql"
TOOLS = {route + "_" + op: (route, op) for route in ("a", "b") for op in ("example", "save", "read")}
SHAPES = {"example": {"id": "", "amount": ""}, "save": {"case_key": 0, "id": "", "amount": ""}, "read": {"case_key": 0}}
# TEXT演算だけで予行する。期待値はこの式から作らない。
LOCAL_SELECT = """SELECT i AS id,
CASE WHEN instr(d,'.')=0 THEN d || '.000000000000000000'
ELSE substr(d || '000000000000000000',1,instr(d,'.')+18) END AS amount
FROM (SELECT /*id*/'0' AS i, /*amount*/'0' AS d)"""


def verify():
    inherited = t05.verify()
    packaged = (b.ROOT / a.BINARY).parent
    for example in (CHECK, EXAMPLE):
        require(a.digest(packaged / example.relative_to(ROOT)) == a.digest(example), "同梱例の同一性")
    manifest = HERE / "assets.sha256"
    listed = [line.split("  ", 1) for line in manifest.read_text().splitlines()]
    files = {str(p.relative_to(ROOT)) for p in HERE.rglob("*") if p.is_file() and p != manifest and "__pycache__" not in p.parts}
    files.update(str(p.relative_to(ROOT)) for p in (CHECK, EXAMPLE, ROOT / "main_test.go",
                 HERE.parent / "sqlserver-t07/remote_t07.py", HERE.parent / "sqlserver-t08/live/control.py",
                 t05.HERE / "assets.sha256"))
    require(len(listed) == len(files) and {p for _, p in listed} == files and
            all(a.digest(ROOT / p) == h for h, p in listed), "T09資材一覧")
    return dict(inherited, t09_manifest=a.digest(manifest))


def table(token, live):
    require(re.fullmatch("[0-9a-f]{32}", token), "表識別子")
    return ("##" if live else "") + "nyanql_t09_" + token


def write_queries(work, token, live, owner=None):
    name = table(token, live)
    if live:
        require(owner is None or type(owner) is int and owner != 0 and -2**31 <= owner < 2**31, "所有ID")
        for op in ("save", "read"):
            source = (HERE / (op + ".sql")).read_text()
            (work / (op + ".sql")).write_text(source.replace("T09_TABLE", name).replace("T09_OWNER", str(owner) if owner is not None else "NULL"))
    else:
        (work / "save.sql").write_text(f"INSERT INTO [{name}] (case_key,precise_id,amount) SELECT /*case_key*/0,id,amount FROM ({LOCAL_SELECT});")
        (work / "read.sql").write_text(f"SELECT case_key, precise_id AS id,amount FROM [{name}] WHERE case_key=/*case_key*/0;")


def fixtures(work, token, live):
    write_queries(work, token, live)
    shutil.copyfile(CHECK, work / "precise_check.js")
    if live:
        shutil.copyfile(EXAMPLE, work / "example.sql")
    else:
        (work / "example.sql").write_text(LOCAL_SELECT + ";\n")
    api = {f"sql_{op}": {"sql": [op + ".sql"], **({"paramCheck": "precise_check.js"} if op != "read" else {})}
           for op in SHAPES}
    tools = list(TOOLS)
    for tool, (route, op) in TOOLS.items():
        schema = json.dumps(SHAPES[op])
        script = f"const nyanAcceptedParams = {schema};\n"
        if route == "b" and op != "read":
            script += CHECK.read_text() + "\n"
        args = ", ".join(f"{key}: nyanAllParams.{key}" for key in SHAPES[op])
        script += (HERE / "route.js").read_text() + f'\npreciseOperation("{route}","{op}",{{{args}}});\n'
        (work / (tool + ".js")).write_text(script)
        api[tool] = {"script": tool + ".js"}
    cfg = dict(MaxOpenConnections=1, MaxIdleConnections=1, log={"EnableLogging": False, "Level": "info"})
    if live:
        for name in ("connection-info.js", "connection-info.sql", "encryption.sql"):
            shutil.copyfile(a.T01 / name, work / name)
        identity = t05.t03.IDENTITY
        tools.append(identity)
        api[identity] = {"script": "connection-info.js"}
        cfg.update(DBType="sqlserver", DBHost="127.0.0.1", DBPort="11433", DBName=b.DB,
                   DBUser=t05.t03.LOGIN, DBPasswordEnv=b.PASSWORD, DBCAFile=str(t05.CA), DBTrustServerCertificate=False)
    else:
        cfg.update(DBType="sqlite", DBName=str(work / "offline.sqlite"))
    api["t09"] = {"type": "mcp", "transport": "stdio", "tools": tools}
    (work / "config.json").write_text(json.dumps(cfg))
    (work / "api.json").write_text(json.dumps(api))
    return tools
