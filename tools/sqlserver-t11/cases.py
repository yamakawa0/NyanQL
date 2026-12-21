"""T11の固定ベクトル、読み取り専用SQL、独立したJSON期待値。"""
import base64
import json
import uuid
from dataclasses import dataclass
from pathlib import Path

HERE = Path(__file__).resolve().parent
VECTORS = json.loads((HERE / "vectors.json").read_text())


@dataclass
class Case:
    id: str
    sql_type: str
    sql: str
    rows: list
    reject: str = ""
    vector: dict | None = None


def json_size(rows):
    # encoding/json既定のHTMLエスケープを含むSQL結果本体。MCPの外形は含めない。
    text = json.dumps(rows, ensure_ascii=False, separators=(",", ":"), sort_keys=True)
    for char in "<>&\u2028\u2029":
        text = text.replace(char, "\\u%04x" % ord(char))
    return len(text.encode("utf-8"))


def typed(v, live):
    guid = v["type"] == "UNIQUEIDENTIFIER"
    src, stored, value = v["input"], v["stored"], v["value"]
    length = len(bytes.fromhex(stored)) if stored is not None else None
    if live:
        literal = "NULL" if src is None else ("'" + src + "'" if guid else "0x" + src)
        expr = f"CAST({literal} AS {v['type']})"
        raw = "CONVERT(binary(16), v)" if guid else "v"
        fields = f"v, CONVERT(varchar(max), {raw}, 2) AS hx, CAST(DATALENGTH(v) AS int) AS n"
        if guid:
            fields += ", LOWER(CONVERT(char(36), v)) AS ref"
    elif guid:
        expr = "CAST(" + ("NULL" if src is None else "'" + src + "'") + " AS UUID)"
        # DuckDBはUUIDを標準文字列表記で投影する。独立した固定wire順はGo・実DBで照合。
        fields = "CAST(v AS VARCHAR) AS v, CAST(v AS VARCHAR) AS ref"
    else:
        # 固定長の補完後の既知バイトを予行データにする。SQL Serverは上のCASTで補完する。
        expr = "CAST(NULL AS BLOB)" if stored is None else f"from_hex('{stored}')"
        fields = "to_base64(v) AS v, upper(hex(v)) AS hx, octet_length(v) AS n"
    row = {"v": value}
    if live or not guid:
        row.update(hx=stored, n=length)
    if guid:
        row["ref"] = value
    return Case(v["id"], v["type"], f"SELECT {fields} FROM (SELECT {expr} AS v) AS source", [row], vector=v)


def cases(live):
    result = [typed(v, live) for v in VECTORS]
    for i, count in enumerate((2, 3, 4), 1):
        sql = f"SELECT n FROM (VALUES (1),(2),(3),(4)) AS nums(n) WHERE n <= {count} ORDER BY n"
        result.append(Case(f"C0{i}", "INT", sql, [{"n": n} for n in range(1, count+1)], "rows" if count == 4 else ""))
    binary = "CAST(0x00FF80 AS varbinary(3))" if live else "to_base64(from_hex('00FF80'))"
    rep = "REPLICATE" if live else "repeat"
    for i, count in enumerate((998, 999, 1000), 1):
        sql = f"SELECT {binary} AS bin, {rep}('a', {count}) AS pad"
        result.append(Case(f"D0{i}", "VARBINARY + VARCHAR", sql, [{"bin": "AP+A", "pad": "a"*count}],
                           "bytes" if count == 1000 else ""))
    for name, n in (("D04", 756), ("D05", 769)):
        # 756バイトはBase64で1008文字、769バイトは1028文字（末尾==）。
        expr = (f"CONVERT(varbinary(max), REPLICATE('FA', {n}), 2)" if live else
                f"to_base64(from_hex(repeat('FA', {n})))")
        encoded = base64.b64encode(bytes([250])*n).decode("ascii")
        result.append(Case(name, "VARBINARY(MAX)", "SELECT " + expr + " AS bin", [{"bin": encoded}],
                           "bytes" if n == 769 else ""))
    # 2行を合算。括弧・区切り・NULL・空文字・UTF-8・HTML・制御文字を含む。
    text = '猫<&>"\n\\'
    special = ("N'猫<&>' + NCHAR(34) + NCHAR(10) + NCHAR(92)" if live else
               "'猫<&>' || chr(34) || chr(10) || chr(92)")
    for name, count, category in (("D06", 0, ""), ("D07", 1, "bytes")):
        base = [{"i": 1, "v": text, "x": None}, {"i": 2, "v": "", "x": ""}]
        pad = 1024 - json_size(base) + count
        base[1]["v"] = "a"*pad
        sql = (f"SELECT 1 AS i, {special} AS v, CAST(NULL AS varchar(1)) AS x UNION ALL "
               f"SELECT 2, {rep}('a', {pad}), '' ORDER BY i")
        result.append(Case(name, "NVARCHAR・NULL", sql, base, category))
    return result


def check_vector(v, row, require):
    value = row["v"]
    if v["stored"] is None:
        require(value is None, "SQL NULL")
        return {"null_match": True}
    raw = bytes.fromhex(v["stored"])
    if v["type"] == "UNIQUEIDENTIFIER":
        require(type(value) is str and value == str(uuid.UUID(bytes_le=raw)) == v["value"], "GUID形式・順序")
        return {"guid_match": True}
    require(type(value) is str and value == v["value"], "標準Base64表記")
    decoded = base64.b64decode(value, validate=True)
    require(decoded == raw and len(decoded) == len(raw) and base64.b64encode(decoded).decode() == value,
            "Base64復元")
    return {"decoded_length": len(decoded), "bytes_match": True}
