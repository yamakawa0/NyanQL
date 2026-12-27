"""合成stdio子。固定ケースの送信順を検査し、指定された一点だけを変更する。"""
import json
from pathlib import Path
import sys
import time

MODE = sys.argv[1]
CASES = json.loads((Path(__file__).resolve().parents[1] / "internal/probe/cases.json").read_text())
out = sys.stdout.buffer


def log(event, **fields):
    print(json.dumps(dict(level="INFO", msg=event, api="t14", **fields)), file=sys.stderr, flush=True)


def emit(data):
    out.write(data)
    out.flush()


def main():
    if MODE == "early_exit":
        return 7
    if MODE == "ahead":
        emit(b"{")
    log("mcp_stdio_starting")
    if MODE == "backpressure":
        time.sleep(6)
        return 1
    for case in CASES:
        request = json.loads(sys.stdin.buffer.readline())
        if request != case["request"]:
            return 8
        if request["method"] == "notifications/initialized":
            if MODE == "notification_reply":
                emit(b'{"jsonrpc":"2.0","id":2,"result":{}}\n')
            continue
        if request["id"] == 1 and MODE == "late":
            time.sleep(6)
        if request["id"] == 3 and MODE == "stderr_load":
            for _ in range(120):
                log("config_loaded", padding="x" * 1800)
        if request["id"] == 1 and MODE == "stderr_over":
            for _ in range(2000):
                log("config_loaded", padding="x"*1024)
        if request["id"] == 1 and MODE == "early_stop":
            log("mcp_stdio_stopped")
        if request["id"] == 3 and MODE == "private_field":
            log("starting", access_token="synthetic")
        if request["id"] == 3 and MODE == "privacy":
            log("starting", sample="T14_SYNTHETIC_PRIVATE_MARKER")
        if "body" in case:
            body = case["body"]
            if request["id"] == 4:
                if MODE == "row_order":
                    body["rows"].reverse()
                if MODE == "count":
                    body["rows"].pop()
                if MODE == "null":
                    body["rows"][1]["value"] = ""
            if request["id"] == 3 and MODE == "json_type":
                body["rows"][0]["ok"] = True
            text = json.dumps(body) if MODE != "dual" else "{}"
            result = {"content": [{"text": text, "type": "text"}], "structuredContent": body}
        else:
            result = case["result"]
        reply = {"id": request["id"], "jsonrpc": "2.0", "result": result}
        if request["id"] == 1 and MODE == "version":
            result["serverInfo"]["version"] = "wrong"
        if request["id"] == 2 and MODE == "schema":
            result["tools"][1]["inputSchema"].pop("required")
        if request["id"] == 1 and MODE == "wrong_id":
            reply["id"] = 5
        if request["id"] == 1 and MODE == "missing_id":
            del reply["id"]
        data = json.dumps(reply).encode() + b"\n"
        if request["id"] == 1:
            if MODE == "bad_json":
                data = b"}\n"
            if MODE == "bad_utf8":
                data = data.replace(b"t14", b"\xff")
            if MODE == "duplicate_key":
                data = data.replace(b'{"id": 1', b'{"id": 7, "id": 1')
            if MODE == "duplicate_reply":
                data += data
            if MODE == "truncated":
                emit(data[:12])
                return 5
        if MODE == "fragmented":
            emit(data[:9])
            data = data[9:]
        emit(data)
    if sys.stdin.buffer.read(1) != b"":
        return 9
    if MODE == "extra_eof":
        emit(b"extra\n")
    if MODE == "no_exit":
        time.sleep(6)
    log("mcp_stdio_stopped")
    return 3 if MODE == "bad_exit" else 0


if __name__ == "__main__":
    sys.exit(main())
