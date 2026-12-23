"""群ごとのDB・ロールの準備と、保持したlib/pq接続による独立観測。"""
import json
import os
from pathlib import Path
import secrets
import select
import subprocess
import sys
import time

from cluster import ADMIN, PORT, Stop, env, ident, need, private_file, spawn

B1 = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(B1))
import pg_offline as pg

a = pg.a


def make_target(cluster, db):
    ident(db)
    product, observer = db + "_p", db + "_r"
    passwords = [secrets.token_hex(24), secrets.token_hex(24)]
    cluster.markers.extend(passwords)
    cluster.sql("postgres", f"""
        CREATE ROLE {product} LOGIN PASSWORD '{passwords[0]}';
        CREATE ROLE {observer} LOGIN PASSWORD '{passwords[1]}';
        CREATE DATABASE {db} TEMPLATE template0;
        REVOKE ALL ON DATABASE {db} FROM PUBLIC;
        GRANT CONNECT ON DATABASE {db} TO {product},{observer};
    """)
    seed = (B1 / "seed.sql").read_text()
    cluster.sql(db, f"""
        BEGIN;
        REVOKE ALL ON SCHEMA public FROM PUBLIC;
        CREATE SCHEMA fixture AUTHORIZATION {ADMIN};
        SET LOCAL search_path=fixture,pg_catalog;
        {seed}
        GRANT USAGE ON SCHEMA fixture TO {product},{observer};
        GRANT SELECT ON fixture.items,fixture.typed TO {product},{observer};
        GRANT INSERT,UPDATE,DELETE ON fixture.items TO {product};
        ALTER DATABASE {db} SET search_path=fixture,pg_catalog;
        COMMIT;
    """)
    for role in (product, observer):
        acl = cluster.sql(db, f"""SELECT
          NOT (rolsuper OR rolcreatedb OR rolcreaterole OR rolreplication OR rolbypassrls)
          AND NOT has_database_privilege(oid,current_database(),'TEMP')
          AND NOT has_database_privilege(oid,current_database(),'CREATE')
          AND NOT EXISTS (SELECT 1 FROM pg_database d WHERE d.datname<>current_database()
                          AND d.datallowconn AND has_database_privilege('{role}',d.oid,'CONNECT'))
          AND NOT has_schema_privilege(oid,'public','CREATE')
          AND NOT has_schema_privilege(oid,'fixture','CREATE')
          AND has_schema_privilege(oid,'fixture','USAGE')
          AND has_table_privilege(oid,'fixture.items','SELECT')
          AND has_table_privilege(oid,'fixture.typed','SELECT')
          AND (has_table_privilege(oid,'fixture.items','INSERT') = {str(role==product).lower()})
          AND (has_table_privilege(oid,'fixture.items','UPDATE') = {str(role==product).lower()})
          AND (has_table_privilege(oid,'fixture.items','DELETE') = {str(role==product).lower()})
          AND NOT has_table_privilege(oid,'fixture.items','TRUNCATE')
          AND NOT has_table_privilege(oid,'fixture.typed','INSERT,UPDATE,DELETE')
          FROM pg_roles WHERE rolname='{role}';""")
        need(acl == "t", "専用権限")
    oids = json.loads(cluster.sql(db, """SELECT json_build_array(d.oid::int8,n.oid::int8,
        i.oid::int8,t.oid::int8) FROM pg_database d, pg_namespace n, pg_class i, pg_class t
        WHERE d.datname=current_database() AND n.nspname='fixture' AND i.relnamespace=n.oid
        AND t.relnamespace=n.oid AND i.relname='items' AND t.relname='typed'
        AND d.datdba=n.nspowner AND i.relowner=d.datdba AND t.relowner=d.datdba
        AND pg_get_userbyid(d.datdba)=current_user;"""))
    need(type(oids) is list and len(oids) == 4 and all(type(i) is int and i > 0 for i in oids), "専用OID")
    common = dict(DB=db, Host=str(cluster.sock), Cluster=cluster.cluster, OIDs=oids)
    return [dict(common, Role=r, Password=p) for r, p in zip((product, observer), passwords)]


def gate_sql(t):
    db, role, cluster = (ident(t[k]) for k in ("DB", "Role", "Cluster"))
    dbid, schema, items, typed = t["OIDs"]
    return f"""SELECT 1 AS ok WHERE CASE WHEN current_database()='{db}' AND current_user='{role}'
      AND current_schema()='fixture' AND current_setting('cluster_name')='{cluster}'
      AND current_setting('server_version_num')='140012' AND inet_server_addr() IS NULL
      AND current_setting('listen_addresses')='' AND current_setting('port')='{PORT}'
      AND inet_client_addr() IS NULL
      AND (SELECT oid FROM pg_database WHERE datname=current_database())={dbid}::oid
      AND 'fixture'::regnamespace::oid={schema}::oid AND 'items'::regclass::oid={items}::oid
      AND 'typed'::regclass::oid={typed}::oid AND pg_backend_pid()=/*pid*/0
      AND pg_backend_pid()<>/*observer*/0
      THEN set_config('application_name',/*ticket*/'x',false)=/*ticket*/'x' ELSE false END"""


def product_files(work, target, group, write_secret=private_file):
    sql = {**pg.queries(), "gate": gate_sql(target)}
    apis = {}
    for key, statement in sql.items():
        (work / (key + ".sql")).write_text(statement)
        apis[key] = {"sql": [key + ".sql"]}
    js = (B1 / "entry.js").read_text()
    needle = 'const queries = ['
    need(js.count(needle) == 1, "固定JS")
    (work / "entry.js").write_text(js.replace(needle, needle + '"gate",'))
    (work / "input.js").write_bytes((pg.A / "input.js").read_bytes())
    apis.update(pair={"sql": ["insert_one.sql", "second.sql"]}, entry={"script": "entry.js", "paramCheck": "input.js"},
                t13={"type": "mcp", "transport": "stdio", "tools": ["entry"]})
    (work / "api.json").write_text(json.dumps(apis))
    cfg = dict(DBType="postgres", DBName=target["DB"], DBHost=target["Host"], DBPort=str(PORT),
               DBUser=target["Role"], DBPassword=target["Password"], MaxOpenConnections=1,
               MaxIdleConnections=1, log={"Level": "debug", "EnableLogging": False})
    if group == "limit-byte":
        cfg["sqlResultLimits"] = {"maxBytes": 10}
    if group == "limit-row":
        cfg["sqlResultLimits"] = {"maxRows": 1}
    write_secret(work / "config.json", json.dumps(cfg))


def product_pid(cluster, t, ticket=None):
    # 製品起動前に同じロールの接続0件も確認する。pg_stat_activityのSQL本文は取得しない。
    tag = "" if ticket is None else f" AND application_name='{ident(ticket)}'"
    ids = cluster.sql(t["DB"], f"""SELECT pid FROM pg_stat_activity
        WHERE datname='{ident(t["DB"])}' AND usename='{ident(t["Role"])}'
        AND backend_type='client backend' AND client_addr IS NULL {tag} ORDER BY pid;""")
    if not ids:
        return None
    need(ids.isascii() and ids.isdigit() and int(ids) > 0, "製品セッション数")
    return int(ids)


def reason(exc):
    if isinstance(exc, Stop):
        return str(exc)
    return a.t12.t11.t05.failure(exc)


class Observer:
    """受信バッファは親が所有する。終了時のEOFまで未割当て出力を許可しない。"""
    LIMIT = 16384

    def __init__(self, binary, cluster, target, record):
        self.r, self.cluster = record, cluster
        self.pid = None
        self.synced = True
        self.buffer = bytearray()
        self.requests = record["requests"] = []
        record.update(released=False, stream_complete=False, forced=False)
        self.child = spawn(record, [binary], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                           stderr=subprocess.DEVNULL, bufsize=0, env=env(cluster.home), cwd=cluster.root)
        try:
            self.call("config", target)
        except BaseException:
            try:
                self.close()
            except BaseException as cleanup:
                record["cleanup_failure"] = reason(cleanup)
            raise

    def inspect(self, data):
        try:
            a.a.inspect_private(data, self.cluster.markers)
        except BaseException as exc:
            if reason(exc) == "privacy":
                self.r["privacy"] = "FAIL"
            raise

    def inspect_extra(self):
        data = bytes(self.buffer)
        self.inspect(data)
        for line in data.splitlines():
            try:
                obj = a.a.read_json(line)
            except a.a.Failure:
                continue
            self.inspect(json.dumps(obj, ensure_ascii=False))
        raise Stop("観測器の未割当て出力")

    def idle(self):
        try:
            need(self.synced, "観測器同期未確認")
            if select.select([self.child.stdout], [], [], 0)[0]:
                chunk = os.read(self.child.stdout.fileno(), self.LIMIT)
                need(chunk, "観測器の予定外EOF")
                self.buffer.extend(chunk)
            if self.buffer:
                self.inspect_extra()
            need(self.child.poll() is None, "観測器の予定外終了")
        except BaseException as exc:
            self.synced = False
            self.r.setdefault("first_failure", reason(exc))
            raise

    def chunk(self, deadline):
        remaining = deadline - time.monotonic()
        need(remaining > 0 and select.select([self.child.stdout], [], [], remaining)[0], "観測器期限")
        return os.read(self.child.stdout.fileno(), 8192)

    def value(self, op, resp):
        fields = {"id", "token", "op", "pid", "released" if op == "close" else "value"}
        need(set(resp) == fields and type(resp["pid"]) is int and 0 < resp["pid"] <= 2**31-1
             and self.pid in (None, resp["pid"]), "観測器応答の識別")
        if op == "close":
            need(resp["released"] is True, "観測接続解放")
            return
        value = resp["value"]
        if op in ("config", "identity"):
            need(value is None, "観測接続識別")
        elif op == "rows":
            need(type(value) is list and len(value) <= 8 and all(type(r) is dict and set(r) == {"id","label"}
                 and type(r["id"]) is int and type(r["label"]) is str for r in value), "観測行の構造")
        elif op == "types":
            need(type(value) is list and len(value) == len(native_types()) and all(
                type(r) is dict and set(r) == {"name","db","scan","go","value"}
                and all(type(r[k]) is str for k in ("name","db","scan","go"))
                and type(r["value"]) in (str,int,bool,type(None)) for r in value), "観測型情報の構造")
        elif op == "duplicate":
            need(type(value) is dict and set(value) == {"code","constraint","message_match","rollback"}
                 and type(value["code"]) is str and type(value["constraint"]) is str
                 and type(value["message_match"]) is bool and type(value["rollback"]) is bool, "観測制約違反の構造")
        self.pid = resp["pid"]
        return value

    def call(self, op, target=None):
        step = dict(id=len(self.requests) + 1, op=op, send_state="未送信", received=False, response_valid=False)
        self.requests.append(step)
        try:
            self.idle()
            self.synced = False
            token = secrets.token_hex(16)
            msg = dict(id=step["id"], token=token, op=op)
            if op == "config":
                msg["target"] = target
            data = (json.dumps(msg) + "\n").encode()
            need(len(data) <= 4096, "観測器要求長")
            step["send_state"] = "不明"
            need(self.child.stdin.write(data) == len(data), "観測器送信不明")
            step["send_state"] = "送信済み"
            until = time.monotonic() + 15
            while b"\n" not in self.buffer:
                chunk = self.chunk(until)
                need(chunk, "観測器応答EOF")
                self.buffer.extend(chunk)
                need(len(self.buffer) <= self.LIMIT, "観測器応答長")
            line, _, rest = self.buffer.partition(b"\n")
            self.buffer = bytearray(rest)
            step["received"] = True
            self.inspect(bytes(line))
            resp = a.a.read_json(bytes(line))
            self.inspect(json.dumps(resp, ensure_ascii=False))
            if self.buffer:
                self.inspect_extra()
            need(type(resp) is dict and type(resp.get("id")) is int and resp["id"] == step["id"]
                 and resp.get("token") == token and resp.get("op") == op, "観測器要求・応答の対応")
            value = self.value(op, resp)
            step["response_valid"] = True
            self.synced = op != "close"
            return value
        except BaseException as exc:
            self.synced = False
            step["failure"] = reason(exc)
            self.r.setdefault("first_failure", reason(exc))
            raise

    def drain(self):
        self.child.stdin.close()
        until = time.monotonic() + 5
        while chunk := self.chunk(until):
            self.buffer.extend(chunk)
            need(len(self.buffer) <= self.LIMIT, "観測器終了出力長")
        if self.buffer:
            self.inspect_extra()
        self.r["stream_complete"] = True

    def close(self):
        ack = False
        first = None
        try:
            try:
                if self.synced:
                    self.call("close")
                    ack = True
            except BaseException as exc:
                first = exc
            # 同期喪失時もEOFだけを渡してGoのdeferで専有接続とプールを解放する。
            try:
                self.drain()
            except BaseException as exc:
                self.r["drain_failure"] = reason(exc)
                if first is None:
                    raise
            if first is not None:
                raise first
            code = self.child.wait(timeout=5)
            need(ack and self.r["stream_complete"] is True and code == 0, "観測器の終了・解放")
        except BaseException as exc:
            self.r.setdefault("first_failure", reason(exc))
            self.r["cleanup_failure"] = reason(exc)
            raise
        finally:
            self.synced = False
            prior = sys.exc_info()[1]
            try:
                if self.child.poll() is None:
                    try:
                        self.child.wait(timeout=1)
                    except subprocess.TimeoutExpired:
                        self.child.kill()
                        self.r["forced"] = True
                self.r.update(exit=self.child.wait(timeout=5), reaped=True)
                self.child.stdin.close()
                self.child.stdout.close()
            except BaseException as exc:
                self.r["cleanup_failure"] = reason(exc)
                if prior is None:
                    raise
        self.r["released"] = True


def native_types():
    dbtypes = "TEXT TEXT TEXT INT4 INT8 NUMERIC BOOL TIMESTAMP TIMESTAMPTZ BYTEA BYTEA TEXT JSON JSONB".split()
    scan = {"TEXT":"string", "INT4":"int32", "INT8":"int64", "BOOL":"bool", "BYTEA":"[]uint8",
            "TIMESTAMP":"time.Time", "TIMESTAMPTZ":"time.Time"}
    values = {**pg.TYPES, "json_bytes":'{"k":1}', "doc":"[1]", "docb":'{"k": 1}'}
    actual_type = {"missing":"<nil>", "n":"int64", "amount":"[]uint8", "doc":"[]uint8", "docb":"[]uint8"}
    return [dict(name=k, db=t, scan=scan.get(t,"interface {}"), go=actual_type.get(k,scan.get(t)), value=v)
            for (k,v),t in zip(values.items(),dbtypes)]
