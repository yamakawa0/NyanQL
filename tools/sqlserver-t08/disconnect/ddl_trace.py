"""観測器が完結した応答だけを検証し、DDLと後始末の状態遷移を照合する。"""
from common import require

DATABASE_ERRORS = frozenset("sql_server mssql_unspecified deadline canceled bad_connection transport tx_done unclassified".split())
READ_ERRORS = DATABASE_ERRORS | {"no_rows", "scan", "extra_rows"}
OBSERVATIONS = ("rows", "pending", "visible")
CREATE = (("before_lookup", READ_ERRORS), ("absent", {"already_exists"}), ("create_table", DATABASE_ERRORS),
          ("after_lookup", READ_ERRORS), ("id_valid", {"invalid_id"}), ("seed", DATABASE_ERRORS))
DROP = (("lock", READ_ERRORS), ("owner_lookup", READ_ERRORS), ("owner", {"owner_mismatch"}), ("drop", DATABASE_ERRORS))


def valid(ok):
    require(ok, "観測器診断形式")


def integer(value, low, high):
    return type(value) is int and low <= value <= high


def check_code(code):
    valid(type(code) is dict and code.keys() == {"number", "state", "class"})
    valid(integer(code["number"], -2**31, 2**31-1) and integer(code["state"], 0, 255) and integer(code["class"], 0, 255))


class Trace:
    def __init__(self, events, table, safe):
        valid(type(events) is list and 1 <= len(events) <= 20)
        self.events = events
        self.index = 0
        self.table = table
        self.safe = safe

    def step(self, stage, causes):
        valid(self.index < len(self.events))
        event = self.events[self.index]
        self.index += 1
        valid(type(event) is dict and event.get("stage") == stage and integer(event.get("us"), 0, 2**53-1))
        fields = {"stage", "us"}
        cause = event.get("cause")
        if "cause" in event:
            valid(type(cause) is str and cause in causes)
            fields.add("cause")
        if stage.endswith("_spid") and cause in (None, "spid_mismatch"):
            fields.add("spid_match")
            valid(event.get("spid_match") is (cause is None))
        if stage.endswith("_state") and cause in (None, "depth_mismatch", "state_mismatch"):
            fields.update(("depth_match", "xact_state"))
            depth, state = event.get("depth_match"), event.get("xact_state")
            valid(type(depth) is bool and state in ("-1", "0", "1", "other"))
            expected = "depth_mismatch" if not depth else "state_mismatch" if state != "0" else None
            valid(cause == expected)
        if cause == "sql_server":
            fields |= {"representative"}
            valid("representative" in event)
            rep = event["representative"]
            check_code(rep)
            count = event.get("count", 0)
            valid(integer(count, 0, 2**31-1))
            if count:
                fields |= {"count", "chain"}
                chain = event.get("chain")
                valid(type(chain) is list and len(chain) == min(4, count))
                for item in chain:
                    check_code(item)
                if count <= 4:
                    valid(chain[-1] == rep)
            else:
                valid(rep["number"] != 0)
        valid(event.keys() == fields)
        return cause is None

    def state(self, phase):
        return (self.step(phase + "_spid", READ_ERRORS | {"spid_mismatch"}) and
                self.step(phase + "_state", READ_ERRORS | {"depth_mismatch", "state_mismatch"}))

    def ddl(self, create):
        if create and not self.state("precreate"):
            self.safe = False
            return False
        if not self.step("begin", DATABASE_ERRORS):
            self.safe = False
            return False
        for name, causes in CREATE if create else DROP:
            if not self.step(name, causes):
                self.safe = self.step("rollback", DATABASE_ERRORS) and self.state("rollback")
                return False
            if name == "absent":
                self.table = "creation_unconfirmed"
            if name == "owner":
                self.table = "owner_verified"
        self.safe = self.step("commit", DATABASE_ERRORS) and self.state("commit")
        if self.safe:
            if create:
                self.step("register", ())
            self.table = "owned" if create else "drop_committed"
        return self.safe

    def cleanup(self):
        guard = self.step("safe", {"tx_unconfirmed"})
        valid(guard == self.safe)
        self.safe = guard
        if not guard or self.table == "not_created":
            return guard
        if self.table == "owned" and not self.ddl(False):
            return False
        valid(self.table in ("drop_committed", "creation_unconfirmed"))
        if not (self.step("final_lookup", READ_ERRORS) and self.step("final_absent", {"table_present"})):
            return False
        self.safe = self.state("final")
        if not self.safe:
            return False
        self.table = "dropped_absent" if self.table == "drop_committed" else "creation_absent"
        return True


def validate(cmd, data, ok, report):
    prior = report.get("observer_create_state", {"table": "not_created", "tx_safe": True})
    trace = Trace(data.get("trace"), prior["table"], prior["tx_safe"])
    if cmd == "create":
        valid("observer_create_state" not in report)
        valid(data.keys() == ({"trace", "object_id"} if ok else {"trace"}))
        if ok:
            valid(integer(data["object_id"], -2**31, 2**31-1) and data["object_id"] != 0)
        matched = trace.ddl(True)
    elif cmd in OBSERVATIONS:
        # 応答全体を検証してから観測器の同期・状態・証跡を確定する。
        require(data.keys() == ({"trace", "spid", "rows"} if ok else {"trace"}), "観測器固定項目")
        trace.safe = trace.state("observe")
        matched = trace.safe
        if matched and not ok:
            valid(not trace.step("read_rows", READ_ERRORS))
            matched = False
        if ok:
            spid, rows = data["spid"], data["rows"]
            require(integer(spid, 1, 32767) and spid == report["observer_session"], "観測接続の相違")
            require(type(rows) is list and len(rows) <= 7 and all(
                type(row) is list and len(row) == 3 and all(type(n) is int for n in row) for row in rows
            ), "観測行の形式")
    else:
        valid(data.keys() == {"trace", "table", "tx_safe", "connection_released", "pool_closed"})
        if report.get("observer_state_unconfirmed"):
            trace.safe = False
        matched = trace.cleanup()
        released = trace.step("release", {"release_failed"})
        closed = trace.step("pool", {"pool_failed"})
        valid(data["table"] == trace.table and data["tx_safe"] is trace.safe
              and data["connection_released"] is released and data["pool_closed"] is closed)
        matched = matched and released and closed
    valid(trace.index == len(trace.events) and ok is matched)
    # 応答全体を照合してから保存する。途中で壊れたフレームを成功扱いにしない。
    report["observer_events"][-1]["trace"] = trace.events
    if cmd == "create":
        report["observer_create_state"] = {"table": trace.table, "tx_safe": trace.safe}
    elif cmd in OBSERVATIONS:
        if not trace.safe:
            report["observer_state_unconfirmed"] = True
    else:
        report["observer_cleanup"] = {k: v for k, v in data.items() if k != "trace"}
    if not ok:
        first = next(e for e in trace.events if "cause" in e)
        report.setdefault("observer_first_failure", {"command": cmd, **first})
        return "観測器・" + cmd + "・" + first["stage"] + "・" + first["cause"]
