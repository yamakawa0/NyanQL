"""Go試験の子として固定候補を起動する。FD 3は当該試験が作った模擬TCP待受。"""
import json
import socket
import sys
from pathlib import Path

from common import a, ab, b, require, t05
import cases
from cases import drive, TOOLS
from relay import Relay
from t08c_live import fixtures, product, write_sql


class MockRows:
    def __init__(self, path, fault):
        self.path = path
        self.fault = fault

    def rows(self, mode):
        state = json.loads(self.path.read_text())
        if mode == "visible" and self.fault == "early-normal":
            return state["rows"][:1]  # 観測で確定を捉えられず正常応答が先に届く対照。
        return state["rows"] + ((state["pending"] or []) if mode == "pending" else [])


def rehearse(work, ca, fault):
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
        if fault != "normal":
            index = {"multi-zero": 0, "js-zero": 1}.get(fault, 2)
            cases.CASES = (cases.CASES[index],)
        rejected = False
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
                drive(session, relay, MockRows(work / "synthetic.json", fault), work, markers, report)
            product(work, {"HOME": str(work), b.PASSWORD: password, "GIN_MODE": "release"},
                    relay, report, markers, setup)
        except Exception as exc:
            if fault != "normal":
                reason = t05.failure(exc)
                row, = report["runs"]
                if fault == "multi-zero":
                    require(reason == "先行書込み件数不一致" and row["first_count_before_uplink"] == "zero",
                            "次の上り転送前の停止")
                else:
                    require(reason == "切断前の製品stdoutデータ", "予行の最初の理由不一致")
                    diagnostic = row["early_stdout"]
                    expected_response = "normal" if fault == "early-normal" else "fixed_error"
                    require(diagnostic["response"] == expected_response and diagnostic["rpc"] == "2.0"
                            and diagnostic["id"] == "match" and diagnostic["frame"] == "single"
                            and not row["response_received"] and row["send_state"] == "送信済み", "異常対照の応答分類")
                    expected = {"owner": ("zero", "unknown"), "zero": ("zero", "unknown"), "many": ("other", "unknown"),
                                "first-error": ("unknown", "unknown"), "second-error": ("one", "unknown"),
                                "second-zero": ("one", "zero"), "js-zero": ("zero", "unknown"), "early-normal": ("one", "one")}
                    first, second = expected.get(fault, ("unknown", "unknown"))
                    require((diagnostic["first"], diagnostic["second"]) == (first, second)
                            and diagnostic["tx"] == ("match" if fault in expected else "failed"), "異常対照の進捗分類")
                    require(not diagnostic["fault_cut"], "異常対照での切断")
                    if fault == "early-normal":
                        visible = row["observations"]["visible"]
                        require(visible and set(visible) == {"baseline"} and not row["observations"]["pending"]
                                and diagnostic["partial_success"] == "possible" and not diagnostic["downlink_held"],
                                "早期正常応答の観測履歴")
                require(not any(e["event"] == "fault_cut" for e in report["relay_events"])
                        and "recovery" not in row and relay.generation == 1 and report["reaped"]
                        and not report.get("eof") and "output_inspection_failure" not in report, "異常対照の停止・回収")
                rejected = True
            else:
                print("停止", t05.failure(exc), "完了ケース", sum(r["status"] == "PASS" for r in report["runs"]),
                      "中継", [(e["generation"], e["event"]) for e in report["relay_events"]])
                return 1
        finally:
            relay.close()
        if rejected:
            require(report["relay_closed"], "異常停止後の中継解放")
            print("異常対照の停止・回収・中継解放成功")
            return 0
        require(report["eof"] and report["reaped"] and not report["forced"] and report["relay_closed"]
                and report["privacy"] == "PASS" and len(report["runs"]) == 3, "予行停止結果")
        print("切断3件・独立回復3件・4世代・最終3行・EOF終了・秘密検査・回収成功")
        return 0


if __name__ == "__main__":
    try:
        result = rehearse(Path(sys.argv[1]), Path(sys.argv[2]), sys.argv[3])
    except Exception as exc:
        print("予行の開始・回収失敗", t05.failure(exc))
        result = 1
    sys.exit(result)
