"""T02-B配布候補予行。接続先はこのプロセスが所有する一時リスナーだけ。"""

from concurrent.futures import ThreadPoolExecutor
import os
from pathlib import Path
import platform
import secrets
import select
import socket
import struct
import tempfile

import live_b as b
import peer
import run as a
from b_output import REFERENCE, require

DONE = b"\xfd" + bytes(12)


def wide(text):
    return text.encode("utf-16-le")


def result_row(columns):
    # T01の2本のSELECTに必要なINT4とNVARCHARだけを返す。
    metadata = bytearray(b"\x81" + struct.pack("<H", len(columns)))
    values = bytearray(b"\xd1")
    for name, value in columns.items():
        metadata.extend(bytes(6))  # user type, flags
        if isinstance(value, int):
            metadata.append(0x38)
            values.extend(struct.pack("<i", value))
        else:
            encoded = wide(value)
            metadata.extend(b"\xe7\x00\x01" + bytes(5))
            values.extend(struct.pack("<H", len(encoded)) + encoded)
        metadata.extend(bytes([len(name)]) + wide(name))
    return metadata + values + DONE


def synthetic_session(read, reply, expected, db, login, negative, trace):
    packet = peer.receive(read, 0x10)
    # LOGIN7のパスワード欄と合成入力をメモリで比較する。受信値は復元・表示・保存しない。
    offset, length = struct.unpack_from("<HH", packet, 44)
    transformed = bytes((((c << 4) & 255) | (c >> 4)) ^ 0xA5 for c in wide(expected))
    require(packet[offset:offset + 2 * length] == transformed, "synthetic password transport")
    trace.append("login")
    if negative:
        error = struct.pack("<IBBH", 18456, 1, 14, 0) + bytes(6)
        reply(b"\xaa" + struct.pack("<H", len(error)) + error + b"\xfd\x02" + bytes(11))
        return
    reply(bytes.fromhex("ad 0a 00 01 74 00 00 04 00 00 00 00 01") + DONE)
    require(wide("select 1;") in peer.receive(read, 1), "fixture ping")
    reply(DONE)
    for filename in ("select-one.sql", "connection-info.sql"):
        tx = peer.receive(read, 14)
        header = int.from_bytes(tx[:4], "little")
        require(tx[header:header+2] == b"\x05\0", "fixture begin")
        descriptor = b"\x08\x01" + bytes(7)
        reply(b"\xe3\x0b\0\x08" + descriptor + b"\0" + DONE)
        sql = peer.receive(read, 1)
        header = int.from_bytes(sql[:4], "little")
        wanted = (a.T01 / filename).read_text()
        require(sql[header:].decode("utf-16-le").split() == wanted.split(), "fixture select")
        columns = ({"ok": 1} if filename == "select-one.sql" else
                   {**REFERENCE, "db_name": db, "login_name": login, "session_id": 81, "can_view_connections": 0})
        reply(result_row(columns))
        tx = peer.receive(read, 14)
        header = int.from_bytes(tx[:4], "little")
        require(tx[header:header+2] == b"\x07\0", "fixture commit")
        reply(b"\xe3\x0b\0\x09\0" + descriptor + DONE)
        trace.append(filename)
    require(not read(1), "fixture EOF")


def main():
    os.umask(0o077)
    require((platform.system(), platform.machine()) == ("Darwin", "arm64"), "platform")
    b.verify(b.ROOT)
    db, login = ["fixture_" + secrets.token_hex(12) for _ in range(2)]
    correct = " " + secrets.token_urlsafe(16) + '/"+%日本 '
    wrong = secrets.token_urlsafe(32)
    with tempfile.TemporaryDirectory(prefix="nyanql-t02-b-mock-") as directory:
        work = Path(directory)
        context = peer.certificate_files(work)["control"]

        def trial(case, level, row):
            negative = case == "B03"
            trace = []
            def simulate(read, reply):
                synthetic_session(read, reply, wrong if negative else correct, db, login, negative, trace)

            with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as listener, ThreadPoolExecutor(1) as pool:
                listener.bind(("127.0.0.1", 0))
                port = listener.getsockname()[1]
                require(port != 11433, "dedicated mock port")
                listener.listen()
                future = pool.submit(peer.session, listener, context, "control", trace, simulate)
                try:
                    b.product(b.ROOT, work, port, db, login, work/"ca.pem", correct, wrong, case, level, row)
                finally:
                    future.result(timeout=8)
                require(not select.select([listener], [], [], 0)[0], "unexpected connection")
            require("tls_established" in trace and trace.count("login") == 1, "fixture login count")
            print("mock", case, level, "PASS", row["exit_code"], flush=True)

        rows = []
        b.sequence("positive", None, b.special_condition(correct), trial, lambda: False, rows)
        for level in b.LEVELS:
            b.sequence("approved-failure", level, b.special_condition(correct), trial, lambda: True, rows)
        require(len(rows) == 8 and all(r["reaped"] and not r["forced"] and r["privacy"] == "PASS" for r in rows),
                "mock cleanup")
    require(not work.exists(), "fixture cleanup")


if __name__ == "__main__":
    try:
        main()
    except a.Failure as err:
        raise SystemExit("予行停止 " + str(err)) from None
    except Exception as err:
        raise SystemExit("予行停止 " + type(err).__name__) from None
