"""確定・応答保留・対象世代の切断を一つの制御ループで順序付ける。"""
import json
import os
import select
import socket
import time

from early import console, frame_boundary, count_class
from common import Failure, a, ab, b, now, require, same, t05

CASES = (("D02-multi", 201, "multi_case"), ("D02-js", 202, "shared"),
         ("D05", 501, "multi_case"))
SEED = [(100, 7)]
TOOLS = ["connection_info", "health", "multi_case", "shared"]


def snapshot(rows, values, previous):
    """全行と物理IDを検査。成功した既知行のIDだけを保存する。"""
    require(type(rows) is list and len(rows) == len(values) < 7, "確定行数・重複または部分保存")
    ids = []
    for r, (key, value) in zip(rows, values):
        require(type(r) is list and len(r) == 3 and all(type(n) is int for n in r)
                and 0 < r[0] < 2**31 and r[1:] == [key, value], "行の型・キー・値")
        ids.append(r[0])
    require(ids == sorted(set(ids)) and ids[:len(previous)] == previous, "対象外行・物理ID")
    return ids


def compare_rows(rows, values, previous, record, interval):
    try:
        return snapshot(rows, values, previous)
    except Failure as exc:
        record["observation_mismatch"] = interval
        raise Failure(f"{interval}：{exc}") from None


class Session(t05.Session):
    def __init__(self, child, io, relay):
        super().__init__(child, io)
        self.relay = relay
        self.cut_row = None
        self.check_uplink = None

    def check_before_cut(self, row, stage):
        try:
            self.relay.check_peers(row["generation"])
            out = self.child.stdout
            require(not self.pending, "切断前の製品stdoutデータ")
            require(out in self.io.get_map(), "切断前の製品stdout EOF")
            if select.select([out], [], [], 0)[0]:
                first = os.read(out.fileno(), 1)
                if first:
                    self.pending.extend(first)  # 異常停止時の秘密検査へ引き継ぐ。
                    self.stdout_size += 1
                    raise Failure("切断前の製品stdoutデータ")
                self.io.unregister(out)
                raise Failure("切断前の製品stdout EOF")
            require(self.child.poll() is None, "切断前の製品終了")
        except (Failure, OSError, ValueError) as exc:
            reason = str(exc) if isinstance(exc, Failure) else "切断前の監視I/O異常"
            row["cut_check"] = dict(stage=stage, at=now(), ok=False, reason=reason)
            if reason == "切断前の製品stdoutデータ":
                row["cut_check"]["buffer_at_detection"] = frame_boundary(self.pending)
            self.relay.event("precut_rejected")
            raise Failure(reason) from None
        if stage == "切断直前":
            row["cut_check"] = dict(stage=stage, at=now(), ok=True, stdout_clear=True,
                                    product_running=True, peers_open=True)
            self.relay.event("precut_checked")

    def wait_for_uplink(self, row, deadline):
        while True:
            self.check_before_cut(row, "上り待機")
            remaining = deadline - time.monotonic()
            require(remaining > 0, "次の上り待機期限")
            # 保留したソケットは転送しない。製品終了と両端の半閉鎖も定期的に検査する。
            ready = select.select([self.relay.front, self.child.stdout], [], [], min(remaining, 0.05))[0]
            self.check_before_cut(row, "上り待機")
            if self.relay.front in ready:
                require(self.relay.front.recv(1, socket.MSG_PEEK), "切断前の製品側EOF")
                return

    def pump(self, deadline):
        streams = [k.fileobj for k in self.io.get_map().values()]
        ready = select.select([*streams, *self.relay.readers()], [], [], max(0, deadline - time.monotonic()))[0]
        require(ready and time.monotonic() < deadline, "試験監視期限")
        if any(fd in ready for fd in streams):
            super().pump(deadline)
        if self.cut_row is not None:
            if self.check_uplink and self.relay.front in ready and self.relay.sent_up and not self.relay.hold_up:
                # 次の上りの前に、製品が先に書いた完了ログをローカルパイプから回収する。
                while self.io.select(0):
                    super().pump(deadline)
                self.check_before_cut(self.cut_row, "上り転送前")
                self.check_uplink()
            self.check_before_cut(self.cut_row, "中継処理前")
        self.relay.service(ready)

    def received(self, row, markers, until):
        while b"\n" not in self.pending:
            require(self.child.stdout in self.io.get_map() and len(self.pending) < a.MAX_EMBEDDED_BYTES, "MCP応答欠落・上限")
            self.pump(until)
        raw = bytes(self.pending)
        self.pending.clear()
        row.update(response_received=True, response_at=now())
        a.inspect_private(raw, markers)
        require(raw.endswith(b"\n") and raw.count(b"\n") == 1 and len(raw) <= a.MAX_EMBEDDED_BYTES, "MCP応答境界")
        msg = a.read_json(raw)
        require(type(msg) is dict and msg.keys() == {"jsonrpc", "id", "result"} and msg["jsonrpc"] == "2.0"
                and type(msg["id"]) is int and msg["id"] == row["id"], "MCP応答ID")
        return msg["result"]

    def send_tool(self, row, tool, args):
        self.mutation_row = row
        try:
            self.send(b.request("tools/call", row["id"], name=tool, arguments=args))
        finally:
            self.mutation_row = None


def health(session, number, markers, observer, relay, row, reconnect=False):
    row.update(id=number, started=now(), send_state="未送信", response_received=False)
    if reconnect:
        relay.recovery(lambda: session.send_tool(row, "health", {}))
    else:
        session.send_tool(row, "health", {})
    reply = session.received(row, markers, time.monotonic() + 10)
    a.inspect_json(reply, markers)
    body = ab.output.tool_body(reply)
    values = body.get("health")
    require(type(values) is list and len(values) == 1 and type(values[0]) is dict, "回復SQL応答")
    spid = values[0].get("spid")
    require(type(spid) is int and 1 <= spid <= 32767 and spid != observer, "回復SPID")
    same(body, {"health": [{"probe": 1, "spid": spid, "depth": 1, "state": 1}]}, "回復SQLの値・Tx")
    require(not session.logs(markers) and relay.front is not None, "回復時の接続・ログ")
    row.update(session=spid, generation=relay.generation, depth=values[0]["depth"],
               state=values[0]["state"], probe=values[0]["probe"], health_match=True, ended=now())


def complete_logs(session, markers):
    entries = []
    for line in bytes(session.errors).split(b"\n")[:-1]:
        a.inspect_private(line, markers)
        entry = a.read_json(line)
        a.inspect_json(entry, markers)
        require(isinstance(entry, dict), "ログ形式")
        entries.append(entry)
    return entries


def first_progress(log, case, work):
    if case in ("D02-js", "D05"):
        return (log.get("level"), log.get("msg"), log.get("message")) == ("DEBUG", "script_console", "t08c-first-one")
    return (log.get("level"), log.get("msg"), log.get("api"), log.get("file"),
            type(log.get("rows_affected")), log.get("rows_affected")) == (
                "DEBUG", "sql_mutation_completed", "pair", str(work / "first.sql"), int, 1)


def check_target(reply, logs, case, work, markers):
    # 固定共通エラー以外の平文・生ログを証跡に残さない。
    a.inspect_private(json.dumps(reply, ensure_ascii=False), markers)
    if type(reply) is not dict or reply.get("isError") is not True or reply != t05.ERROR:
        a.inspect_json(reply, markers)
    same(reply, t05.ERROR, "切断要求の失敗応答未確認・部分成功")
    require(progress_complete(logs, case, work), "書込み件数・共有Txの進捗未確認")


def progress_complete(logs, case, work):
    if not logs:
        return False
    require(console(logs[0]) == "t08c-tx-ok", "書込み前の共有Tx未確認")
    if len(logs) == 1:
        return False
    require(first_progress(logs[1], case, work), "先行成功進捗")
    if case != "D05":
        require(len(logs) == 2, "先行書込み後の余分な進捗")
        return True
    if len(logs) == 2:
        return False
    require(len(logs) == 3 and console(logs[2]) == "t08c-second-one", "COMMIT前の2件目")
    return True


def check_cycle(row, events, pending):
    gen = row["generation"]
    observed = "pending_observed" if pending else "commit_observed"
    held = "next_request_held" if pending else "reply_held"
    expected = [(gen, name) for name in ("armed", "target_forwarded", observed, held, "precut_checked", "fault_cut", "error_received", "recovery_sent")]
    expected.append((gen + 1, "connected"))
    same([(e["generation"], e["event"]) for e in events], expected, "対象世代・切断・回復の順序")
    check = row.get("cut_check", {})
    require(check.get("stage") == "切断直前" and all(check.get(k) is True for k in
            ("ok", "stdout_clear", "product_running", "peers_open")), "切断直前の検査未確認")
    require(row["cut_generation"] == gen and row["send_state"] == "送信済み" and row["response_received"] is True
            and row["error_match"] is True and row["recovery"]["send_state"] == "送信済み"
            and row["recovery"]["response_received"] is True and row["recovery"]["health_match"] is True
            and row["recovery"]["generation"] == gen + 1, "対象要求または回復未成立")


def drive(session, relay, obs, work, markers, report):
    observer = report["observer_session"]
    values = list(SEED)
    ids = snapshot(obs.rows("rows"), values, [])
    health(session, 4, markers, observer, relay, report.setdefault("baseline", {}))
    control = report["baseline"]
    for i, (case, key, tool) in enumerate(CASES):
        number = 5 + 2 * i
        gen = relay.generation
        pending = case.startswith("D02")
        added = [(key, 11)] + ([(key, 22)] if case == "D05" else [])
        after = values if pending else values + added
        row = dict(case=case, logical_id=key, id=number, started=now(), generation=gen,
                   expected_after=len(after), send_state="未送信",
                   response_received=False, status="FAIL")
        report["runs"].append(row)
        row["observations"] = {"visible": [], "pending": []}
        row["before"] = snapshot(obs.rows("rows"), values, ids)
        until = time.monotonic() + 10  # 固定製品のSQL期限30秒より先に打ち切る。
        def observe(mode):
            series = row["observations"].get(mode)
            if series is not None:
                series.append("unavailable")
            rows = obs.rows(mode)
            if series is not None:
                series[-1] = "other"
                for tag, expected in (("baseline", values), ("target", values + added)):
                    try:
                        snapshot(rows, expected, ids)
                    except Failure:
                        continue
                    series[-1] = tag
                    break
            session.check_before_cut(row, mode + "観測直後")
            return rows

        def gate_reply():
            require(row["send_state"] == "送信済み" and relay.sent_up and relay.generation == gen and not session.pending, "対象世代・送信・応答順")
            if row.get("cut_ready"):
                return pending
            # 受信したこの断片をまだ転送していない時点の独立観測。
            visible = observe("visible")
            if pending:
                dirty = observe("pending")
                snapshot(visible, values, ids)
                if len(dirty) == len(values):
                    snapshot(dirty, values, ids)
                    return True
                row["uncommitted"] = snapshot(dirty, values + added, ids)
                row["before_cut"] = snapshot(visible, values, ids)
                # 以後の上りを保留し、先行SQLの成功ログを待つ間は下りを中継する。
                relay.hold_up = True
            elif len(visible) == len(values):
                compare_rows(visible, values, ids, row, "操作前→確定待ち")
                # COMMIT前はBegin/Execの応答を1断片ずつ転送する。
                return True
            else:
                row["visible_ids"] = compare_rows(visible, after, ids, row, "操作前→初回確定")
                row["before_cut"] = compare_rows(observe("rows"), after, row["visible_ids"], row, "初回確定→切断直前")
            row.update(cut_ready=True, observed_at=now())
            relay.event("pending_observed" if pending else "commit_observed")
            return pending

        first_event = len(report["relay_events"])
        relay.arm(gate_reply)
        session.cut_row = row
        def check_multi_uplink():
            for entry in complete_logs(session, markers):
                if (entry.get("msg") == "sql_mutation_completed" and entry.get("level") == "DEBUG"
                        and entry.get("api") == "pair" and entry.get("file") == str(work / "first.sql")):
                    row["first_count_before_uplink"] = count_class(entry.get("rows_affected"))
                    require(first_progress(entry, case, work), "先行書込み件数不一致")
                    raise Failure("未確定行を確認する前の次の上り")
        session.check_uplink = check_multi_uplink if case == "D02-multi" else None
        require(control["generation"] == gen and control["health_match"] is True, "世代の正常対照未確認")
        row["control_spid"] = control["session"]
        session.send_tool(row, tool, {"logical_id": key, "product_spid": control["session"], "observer_spid": observer})
        while True:
            session.pump(until)
            if not row.get("cut_ready"):
                session.check_before_cut(row, "中継処理後")
                continue
            # stderrに到着した完全な進捗だけで判定し、保留中のデータは転送しない。
            if not progress_complete(complete_logs(session, markers), case, work):
                continue
            row["tx_match"] = True
            if pending:
                session.wait_for_uplink(row, until)
                relay.event("next_request_held")
                row["first_affected"] = 1
            require(time.monotonic() < until and relay.generation == gen and relay.front is not None, "切断成立期限・世代")
            session.check_before_cut(row, "切断直前")
            relay.disconnect("fault_cut")
            session.cut_row = None
            row["cut_generation"] = gen
            break
        reply = session.received(row, markers, until)
        require(time.monotonic() < until, "試験監視期限")
        check_target(reply, session.logs(markers), case, work, markers)
        relay.event("error_received")
        row.update(error_match=True, cause="対象世代の切断後に固定エラーを観測")
        require(not relay.permit and relay.generation == gen and not session.pending, "対象要求中の新規接続")
        ids = compare_rows(obs.rows("rows"), after, row["before_cut"], row, "切断直前→切断後")
        row["after_cut"] = ids
        health(session, number + 1, markers, observer, relay, row.setdefault("recovery", {}), reconnect=True)
        require(relay.generation == gen + 1 and session.child.poll() is None, "同一製品・次世代の回復")
        ids = row["after_recovery"] = compare_rows(obs.rows("rows"), after, ids, row, "切断後→回復後")
        check_cycle(row, report["relay_events"][first_event:], pending)
        row.update(status="PASS", ended=now())
        control = row["recovery"]
        values = after
    health(session, 5 + 2 * len(CASES), markers, observer, relay, report.setdefault("final_health", {}))
    report["final_rows"] = compare_rows(obs.rows("rows"), values, ids, report, "回復後→最終確認")
