"""Go試験の子として固定候補を起動する。FD 3は当該試験が作った模擬TCP待受。"""
import json
import socket
import sys
from pathlib import Path

from common import a, ab, b, require, t05
from cases import drive, TOOLS
from relay import Relay
from t08c_live import fixtures, product, write_sql


class MockRows:
    def __init__(self, path):
        self.path = path

    def rows(self, mode):
        state = json.loads(self.path.read_text())
        return state["rows"] + ((state["pending"] or []) if mode == "pending" else [])


def rehearse(work, ca):
    b.verify(b.ROOT)
    with socket.socket(fileno=3) as listener:
        address = listener.getsockname()
        require(listener.family == socket.AF_INET and listener.type == socket.SOCK_STREAM
                and address[0] == "127.0.0.1" and address[1] != 11433, "模擬待受FD")
        listener.listen(1)  # 継承したソケットがTCP待受として有効なことを検査する。
        class MockRelay(Relay):
            def dial(self):
                return socket.create_connection(address, timeout=2)
        report = dict(observer_session=59, runs=[], relay_events=[])
        relay = MockRelay(report)
        try:
            token = "1" * 32
            fixtures(work, token, relay.port, ca, "offline_fixture", "offline_db")
            password = "synthetic-only-fixture-password"
            markers = [b.PASSWORD, password]
            def setup(session):
                init = session.request(a.INIT, markers, 15)
                require(init["serverInfo"]["version"] == a.VERSION, "固定候補版")
                session.send(b.request("notifications/initialized"))
                t05.check_tools(session.request(b.request("tools/list", 2), markers, 8), TOOLS)
                ab.same([e["msg"] for e in session.logs(markers)],
                        ["starting", "config_loaded", "api_config_loaded", "mcp_stdio_starting"], "起動ログ")
                write_sql(work, token, 33)
                drive(session, relay, MockRows(work / "synthetic.json"), work, markers, report)
            product(work, {"HOME": str(work), b.PASSWORD: password, "GIN_MODE": "release"},
                    relay, report, markers, setup)
        except Exception as exc:
            print("停止", t05.failure(exc), "完了ケース", sum(r["status"] == "PASS" for r in report["runs"]),
                  "中継", [(e["generation"], e["event"]) for e in report["relay_events"]])
            return 1
        finally:
            relay.close()
        require(report["eof"] and report["reaped"] and not report["forced"] and report["relay_closed"]
                and report["privacy"] == "PASS" and len(report["runs"]) == 3, "予行停止結果")
        print("切断3件・独立回復3件・4世代・最終3行・EOF終了・秘密検査・回収成功")
        return 0


if __name__ == "__main__":
    try:
        result = rehearse(Path(sys.argv[1]), Path(sys.argv[2]))
    except Exception as exc:
        print("予行の開始・回収失敗", t05.failure(exc))
        result = 1
    sys.exit(result)
