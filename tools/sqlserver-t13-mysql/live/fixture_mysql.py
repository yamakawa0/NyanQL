"""群ごとの専用アカウントと、製品のTCPセッションに結び付けた接続先照合。"""
import json
import os
import re
import secrets
import select
import subprocess
import time

from common import C1, PORT, SQL_MODE, TYPES, Stop, Observer, a, accepted, c1, env, ident, need, queries, reason, spawn
from instance import tcp_names


def target_setup(instance, db):
    need(re.fullmatch(r"t13_[bc][0-9]{2}", db), "専用DB名")
    targets = []
    seed = (C1 / "seed.sql").read_text()
    # 表にCHARSETだけを指定すると8.xで文字集合固有の既定照合順序を取り得る。
    need(seed.count("DEFAULT CHARSET=utf8mb4;") == 2, "固定DDL")
    seed = seed.replace("DEFAULT CHARSET=utf8mb4;", "DEFAULT CHARSET=utf8mb4 COLLATE utf8mb4_general_ci;")
    instance.sql(f"CREATE DATABASE {db} CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci; USE {db};\n"
                 + seed)
    for suffix in ("p", "r"):
        role = db+"_"+suffix
        password = secrets.token_hex(24)
        instance.markers.append(password)
        user = f"'{role}'@'127.0.0.1'"
        grants = "SELECT,INSERT,UPDATE,DELETE" if suffix == "p" else "SELECT"
        instance.sql(f"CREATE USER {user} IDENTIFIED WITH caching_sha2_password BY '{password}';"
                     f"GRANT {grants} ON {db}.items TO {user}; GRANT SELECT ON {db}.typed TO {user};")
        plugin = instance.sql(f"SELECT plugin FROM mysql.user WHERE User='{role}' AND Host='127.0.0.1'")
        need(plugin == "caching_sha2_password", "専用アカウントの認証プラグイン")
        grantee = f"CONCAT(QUOTE('{role}'),'@',QUOTE('127.0.0.1'))"
        effective = instance.sql(f"""SELECT table_schema,table_name,privilege_type,is_grantable
            FROM information_schema.table_privileges WHERE grantee={grantee} ORDER BY 1,2,3""")
        expected = [f"{db}\t{table}\t{priv}\tNO" for table, perms in (("items", grants), ("typed","SELECT"))
                    for priv in sorted(perms.split(","))]
        need(effective.splitlines() == expected, "表権限照合")
        elevated = instance.sql(f"""SELECT
          (SELECT COUNT(*) FROM information_schema.user_privileges WHERE grantee={grantee} AND privilege_type<>'USAGE')+
          (SELECT COUNT(*) FROM information_schema.schema_privileges WHERE grantee={grantee})+
          (SELECT COUNT(*) FROM mysql.role_edges WHERE TO_USER='{role}' AND TO_HOST='127.0.0.1')+
          (SELECT COUNT(*) FROM mysql.global_grants WHERE USER='{role}' AND HOST='127.0.0.1')""")
        need(elevated == "0", "専用アカウントの上位権限")
        targets.append(dict(DB=db, Role=role, Password=password, UUID=instance.uuid))
    checks = instance.sql(f"""SELECT table_name,engine,table_collation FROM information_schema.tables
        WHERE table_schema='{db}' ORDER BY table_name""")
    need(checks.splitlines() == [n+"\tInnoDB\tutf8mb4_general_ci" for n in ("items", "typed")], "専用表のエンジン・照合順序")
    return targets


def gate_sql(t):
    db, role = ident(t["DB"]), ident(t["Role"])
    # CASEの真の枝だけでセッション寿命の名前付きロックを取得する。JSONは10バイト。
    return f"""SELECT 1 AS ok WHERE CASE WHEN DATABASE()='{db}'
      AND CURRENT_USER()='{role}@127.0.0.1' AND @@server_uuid='{t["UUID"]}' AND @@port={PORT}
      AND VERSION()='8.3.0' AND @@session.time_zone='+00:00'
      AND @@character_set_connection='utf8mb4' AND @@collation_connection='utf8mb4_general_ci'
      AND @@session.sql_mode='{SQL_MODE}' AND CONNECTION_ID()=/*pid*/0
      AND CONNECTION_ID()<>/*observer*/0 THEN GET_LOCK(/*ticket*/'x',0)=1 ELSE FALSE END"""


def product_files(instance, work, t, group):
    for name, sql in {**queries(), "gate": gate_sql(t)}.items():
        (work / (name+".sql")).write_text(sql)
    apis = {p.stem: dict(sql=[p.name]) for p in work.glob("*.sql")}
    js = (C1 / "entry.js").read_text()
    needle = "const queries = ["
    need(js.count(needle) == 1, "受理済みJS")
    (work / "entry.js").write_text(js.replace(needle, needle+'"gate",'))
    (work / "input.js").write_bytes((c1.A / "input.js").read_bytes())
    apis.update(pair=dict(sql=["insert_one.sql", "second.sql"]),
                entry=dict(script="entry.js", paramCheck="input.js"),
                t13=dict(type="mcp", transport="stdio", tools=["entry"]))
    (work / "api.json").write_text(json.dumps(apis))
    cfg = dict(DBType="mysql", DBHost="127.0.0.1", DBPort=str(PORT), DBUser=t["Role"],
               DBPassword=t["Password"], DBName=t["DB"], MaxOpenConnections=1, MaxIdleConnections=1,
               log=dict(Level="debug", EnableLogging=False))
    if group == "limit-row":
        cfg["sqlResultLimits"] = dict(maxRows=1)
    if group == "limit-byte":
        cfg["sqlResultLimits"] = dict(maxBytes=10)
    instance.secret(work / "config.json", json.dumps(cfg))


def product_id(instance, target, os_pid=None, ticket=None):
    db, role = ident(target["DB"]), ident(target["Role"])
    row = instance.sql(f"SELECT ID, HOST, DB FROM information_schema.processlist WHERE USER='{role}'")
    if os_pid is None:
        need(not row, "起動前の製品セッション")
        return None
    match = re.fullmatch(r"([1-9][0-9]*)\t127\.0\.0\.1:([1-9][0-9]*)\t"+db, row)
    need(match and int(match[2]) <= 65535, "専用製品セッションの一意性")
    need(tcp_names(os_pid, "ESTABLISHED") == [f"127.0.0.1:{match[2]}->127.0.0.1:{PORT}"],
         "製品OSプロセスとDBセッション")
    if ticket is not None:
        need(instance.sql(f"SELECT IS_USED_LOCK('{ident(ticket)}')") == match[1], "製品セッションの要求識別値")
    return int(match[1])


def native_types():
    raw = {**TYPES, "json_text": '{"k":1}', "json_blob": '{"k":1}', "doc": "[1]"}
    db = ("VARCHAR VARCHAR TEXT INT BIGINT DECIMAL DOUBLE BIT TINYINT DATE TIME DATETIME TIMESTAMP "
          "CHAR BINARY VARBINARY BLOB BLOB TEXT BLOB JSON").split()
    scans = {"INT":"sql.NullInt64", "BIGINT":"sql.NullInt64", "TINYINT":"sql.NullInt64",
             "DOUBLE":"sql.NullFloat64", "DATE":"sql.NullTime", "DATETIME":"sql.NullTime", "TIMESTAMP":"sql.NullTime"}
    for k in ("BIT","BINARY","VARBINARY","BLOB"):
        scans[k] = "[]uint8"
    return [dict(name=k, db=t, scan=scans.get(t, "sql.NullString"),
                 go={int:"int64",float:"float64",type(None):"<nil>"}.get(type(v),"[]uint8"), value=v)
            for (k,v),t in zip(raw.items(),db,strict=True)]


DUP = dict(same=0, absent=0, code=1062, state="23000", message_match=True, rollback=True)


class MyObserver(Observer):
    def __init__(self, binary, instance, target, record):
        self.r, self.cluster = record, instance
        self.pid, self.synced, self.buffer = None, True, bytearray()
        self.requests = record["requests"] = []
        record.update(released=False, stream_complete=False, forced=False)
        self.child = spawn(record, [binary], cwd=instance.root, env=env(instance.home), bufsize=0,
                           stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        try:
            # 1要求ずつ。小さい制御フレームもパイプ充満時に無期限に待たない。
            os.set_blocking(self.child.stdin.fileno(), False)
            os.set_blocking(self.child.stderr.fileno(), False)
            self.call("config", target)
        except BaseException:
            try:
                self.close()
            except BaseException as exc:
                record["cleanup_failure"] = reason(exc)
            raise

    def stderr_ready(self, closing=False):
        data = os.read(self.child.stderr.fileno(), 4096)
        self.inspect(data)
        need(not data and closing, "観測器の予定外stderr・EOF")

    def idle(self):
        if select.select([self.child.stderr], [], [], 0)[0]:
            self.synced = False
            try:
                self.stderr_ready()
            except BaseException as exc:
                self.r.setdefault("first_failure", reason(exc))
                raise
        super().idle()

    def call(self, op, target=None):
        step = dict(id=len(self.requests) + 1, op=op, send_state="未送信", received=False, response_valid=False)
        self.requests.append(step)
        try:
            token = secrets.token_hex(16)
            request = dict(id=step["id"], token=token, op=op)
            if op == "config":
                request["target"] = target
            frame = (json.dumps(request) + "\n").encode()
            fd = self.child.stdin.fileno()
            need(len(frame) <= min(4096, os.fpathconf(fd, "PC_PIPE_BUF")), "観測器要求長")
            deadline = time.monotonic() + 15
            self.idle()
            self.synced = False
            step.update(frame_bytes=len(frame), sent_bytes=0, send_state="不明")
            try:
                sent = os.write(fd, frame)
            except (BlockingIOError, BrokenPipeError):
                step["send_state"] = "未送信"
                raise Stop("観測器要求未送信") from None
            step.update(sent_bytes=sent, send_state="送信済み" if sent == len(frame) else "部分送信")
            need(sent == len(frame), "観測器要求の部分送信")

            while b"\n" not in self.buffer:
                chunk = self.chunk(deadline)
                need(chunk, "観測器応答EOF")
                self.buffer.extend(chunk)
                need(len(self.buffer) <= self.LIMIT, "観測器応答長")
            line, _, extra = self.buffer.partition(b"\n")
            self.buffer = bytearray(extra)
            step["received"] = True
            self.inspect(bytes(line))
            reply = a.a.read_json(bytes(line))
            self.inspect(json.dumps(reply, ensure_ascii=False))
            if self.buffer:
                self.inspect_extra()
            need(type(reply) is dict and type(reply.get("id")) is int and reply["id"] == step["id"]
                 and reply.get("token") == token and reply.get("op") == op, "観測器要求・応答の対応")
            value = self.value(op, reply)
            step["response_valid"] = True
            self.synced = op != "close"
            return value
        except BaseException as exc:
            self.synced = False
            step["failure"] = reason(exc)
            self.r.setdefault("first_failure", reason(exc))
            raise

    def chunk(self, deadline):
        streams = [self.child.stdout, self.child.stderr]
        while True:
            left = deadline-time.monotonic()
            need(left > 0, "観測器期限")
            ready = select.select(streams, [], [], left)[0]
            need(ready, "観測器期限")
            if self.child.stderr in ready:
                self.stderr_ready(closing=self.child.stdin.closed)
                streams.remove(self.child.stderr)
            if self.child.stdout in ready:
                return os.read(self.child.stdout.fileno(), 8192)

    def close(self):
        try:
            super().close()
            # stdout EOFとstderr EOFの順序は保証されない。子の回収後に残りも検査。
            tail = self.child.stderr.read(self.LIMIT)
            need(tail is not None, "観測器stderrのEOF未確認")
            self.inspect(tail)
            need(not tail, "観測器終了時の余分なstderr")
        except BaseException as exc:
            self.r.update(released=False, cleanup_failure=reason(exc))
            raise
        finally:
            self.child.stderr.close()

    def value(self, op, reply):
        if op not in ("types", "duplicate"):
            return super().value(op, reply)
        pid = reply.get("pid")
        need(set(reply) == {"id","op","token","pid","value"} and type(pid) is int
             and pid == self.pid and pid > 0, "観測セッション対応")
        expected = native_types() if op == "types" else DUP
        discrepancy = accepted.difference(expected, reply["value"])
        if discrepancy:
            self.r["measurement_difference"] = discrepancy
        a.same(reply["value"], expected, "独立ドライバの固定期待値")
        return reply["value"]
