"""T13回帰専用のstdio対向。新規一時SQLite、固定2操作と同期用の匿名パイプだけを使う。"""
import json
import os
import sqlite3
import sys
from pathlib import Path


def event(work, op, fault):
    data = {"msg": "sql_mutation_completed", "level": "DEBUG", "api": op,
            "file": str(work / (op + ".sql")), "rows_affected": 0}
    if fault == "api":
        data["api"] = "different_api"
    elif fault == "directory":
        data["file"] = str(work.parent / (op + ".sql"))
    elif fault == "extension":
        data["file"] = str(work / (op + ".txt"))
    elif fault == "missing":
        del data["api"]
    elif fault == "level":
        data["level"] = "INFO"
    return data


def log(data):
    print(json.dumps(data), file=sys.stderr, flush=True)


def serve():
    target, fault, signal_fd, history, listing = sys.argv[1:]
    work = Path.cwd().parent
    signal_fd = int(signal_fd)
    log(dict(msg="starting", level="INFO", binary_version="test", go_version="go1.27.4"))
    with sqlite3.connect((work / "fixture.db").as_uri() + "?mode=rw", uri=True) as conn:
        for line in sys.stdin.buffer:
            message = json.loads(line)
            method = message["method"]
            if method == "initialize":
                if fault == "init":
                    log(event(work, target, "valid"))
                body = dict(capabilities={"tools": {"listChanged": False}}, protocolVersion="2025-11-25",
                            serverInfo=dict(name="t13", version="test"))
            elif method == "notifications/initialized":
                continue
            elif method == "tools/list":
                if fault == "list":
                    log(event(work, target, "valid"))
                body = json.loads(Path(listing).read_text())
            elif method == "tools/call":
                op = message["params"]["arguments"]["op"]
                with open(history, "a", encoding="utf-8") as trace:
                    print(op, file=trace, flush=True)
                if op == target:
                    # 先行ログ対照では業務SQLを省略する。正常件数0との区別が目的。
                    if fault not in ("pipe", "buffer", "partial", "between"):
                        sql = {"update_one": "UPDATE items SET label='対象外' WHERE id=90",
                               "delete_one": "DELETE FROM items WHERE id=90"}[op]
                        if conn.execute(sql).rowcount != 0:
                            raise ValueError("固定の対象外行を更新")
                        conn.commit()
                        log(event(work, op, fault))
                    value = {"success": True, "status": 200, "result": {}}
                elif op == "all_rows":
                    value = [dict(id=n, label=v) for n, v in conn.execute("SELECT id,label FROM items ORDER BY id")]
                elif op == "insert_one":
                    count = conn.execute("INSERT INTO items VALUES(11,'回復')").rowcount
                    conn.commit()
                    value = {"rowsAffected": count}
                else:
                    raise ValueError("試験外の要求")
                body = {"structuredContent": {"value": value},
                        "content": [{"type": "text", "text": json.dumps({"value": value})}]}
            else:
                raise ValueError("試験外のメソッド")
            print(json.dumps(dict(jsonrpc="2.0", id=message["id"], result=body)), flush=True)
            before_first = method == "tools/list" and fault in ("pipe", "buffer", "partial")
            between = method == "tools/call" and op == "all_rows" and fault == "between"
            if before_first or between:
                if os.read(signal_fd, 1) != b"x":
                    return
                log(event(work, target, "valid"))
    if fault == "eof":
        log(event(work, target, "valid"))
    log(dict(msg="mcp_stdio_stopped", level="INFO"))


if __name__ == "__main__":
    serve()
