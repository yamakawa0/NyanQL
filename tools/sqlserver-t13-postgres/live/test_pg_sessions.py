"""サーバーを起動せず、実行器のOSパイプ、実行順、所有・停止・削除境界を検査する。"""
import contextlib
import json
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

import cluster as c
import compare_live as live
import fixture as f

a, pg = f.a, f.pg
PRODUCT = dict(DB="t13_b01", Role="t13_b01_p", Cluster="t13_0123456789abcdef",
               Host="/private/tmp/t13b-mock/s", OIDs=[101,102,103,104],Password="synthetic-private-marker")
PEER = r'''
import json, sys, os
from pathlib import Path
work=Path.cwd()
plan=json.loads((work/"frames.json").read_text())
with (work/"history").open("w",buffering=1) as history:
    def log(m):
        print(json.dumps(m),file=sys.stderr,flush=True)
    for line in sys.stdin:
        m=json.loads(line)
        n=m.get("id")
        method=m["method"]
        print(json.dumps([n,method,m.get("params",{}).get("arguments",{}).get("op")]),file=history)
        if n is None:
            continue
        r=plan[str(n)]
        for e in r.get("events",[]): log(e)
        if n==3 and r.get("tag",True):
            (work/"tag").write_text(m["params"]["arguments"]["input"]["ticket"])
        if r.get("eof"): sys.exit(1)
        if r.get("missing"): sys.stdin.read(); sys.exit(1)
        print(json.dumps({"jsonrpc":"2.0","id":n,"result":r["reply"]}),flush=True)
    log({"msg":"mcp_stdio_stopped"})
'''


def wrap(value):
    body = {"value":value}
    return {"content":[{"type":"text","text":json.dumps(body)}],"structuredContent":body}


def frames(section, work, version, product, pid):
    out = {1:dict(reply=dict(protocolVersion="2025-11-25",capabilities={"tools":{"listChanged":False}},
                             serverInfo=dict(name="t13",version=version)),
                  events=[dict(msg="starting",binary_version=version,go_version="go1.27.4")]),
           2:dict(reply={"tools":[dict(name="entry",title="entry",description="",inputSchema=a.SCHEMA)]}),
           3:dict(reply=wrap([{"ok":1}]))}
    for n,case in enumerate(section,4):
        want = case.want
        if case.op == "engine":
            identity = [dict(db=product["DB"],role=product["Role"],cluster=product["Cluster"],
                             version=140012,local_socket=True,pid=pid)]
            want = identity if case.route=="direct" else dict(success=True,status=200,result=identity)
        if case.error:
            msg = "Tool arguments did not match the input schema" if case.error=="input" else "Tool execution failed"
            reply = {"isError":True,"content":[{"type":"text","text":msg}]}
        else:
            reply = wrap(want)
        events = [dict(msg="sql_mutation_completed",level="DEBUG",file=str(work/(op+".sql")),api=case.op,
                       rows_affected=count) for op,count in case.counts]
        events.extend(dict(msg="script_console",message=m) for m in case.markers)
        out[n] = dict(reply=reply,events=events)
    return out


class PipeTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.work = Path(tmp.name).resolve()
        self.peer = self.work/"peer"
        self.peer.write_text("#!"+sys.executable+"\n"+PEER)
        self.peer.chmod(0o700)
        self.cluster = mock.Mock(home=self.work,markers=[PRODUCT["Password"]])

    def run_section(self,section,change=lambda frames:None,change_rows=lambda rows:rows,version=live.VERSIONS[0],
                    product=PRODUCT, pid=41, observer_pid=42):
        self.obs = mock.Mock(pid=observer_pid,synced=True)
        rows = [pg.plan.rows(s.state) for s in section]
        # 異常停止後は、受信履歴の最後の業務要求に対応する状態を再読取りする。
        def observe(op):
            if op=="rows":
                count=len([n for n,_,_ in self.history() if n and n>=4])
                return change_rows(rows[max(0,count-1)])
        self.obs.call.side_effect=observe
        (self.work/"tag").unlink(missing_ok=True)
        (self.work/"history").unlink(missing_ok=True)
        plan=frames(section,self.work,version,product,pid)
        change(plan)
        (self.work/"frames.json").write_text(json.dumps(plan))
        self.record={}
        def discover(cluster,target,ticket=None):
            if not (self.work/"history").exists():
                return None
            if ticket and (not (self.work/"tag").exists() or (self.work/"tag").read_text()!=ticket):
                return None
            return pid
        with mock.patch.object(live,"product_pid",discover):
            return live.run_session(self.cluster,self.peer,version,product,self.obs,section,self.work,self.record)

    def history(self):
        return [json.loads(line) for line in (self.work/"history").read_text().splitlines()]

    def test_both_versions_all_requests(self):
        def group(cluster, helper, binary, version, name, sections, db, record):
            record["sessions"] = []
            facts = []
            index = live.VERSIONS.index(version)
            for section in sections:
                facts.extend(self.run_section(section, version=version, pid=41 + index, observer_pid=53 + index,
                                              product=dict(PRODUCT, DB=db)))
                self.assertEqual([m[2] for m in self.history() if m[1] == "tools/call"],
                                 ["gate"] + [case.op for case in section])
                self.assertTrue(self.record["gate_match"] and self.record["eof"] and self.record["reaped"])
                self.assertEqual((self.record["exit"], self.record["forced"]), (0, False))
                self.assertEqual(self.obs.call.call_args_list.count(mock.call("rows")), len(section))
                record["sessions"].append(self.record)
            return facts
        report = {"groups":[]}
        with mock.patch.object(live, "group_run", group):
            live.compare(self.cluster, None, [self.peer, self.peer], report)
        self.assertEqual(len(report["groups"]), 26)
        for version in live.VERSIONS:
            self.assertEqual(report["totals"][version], dict(starts=23, gates=23, business=70, normal=61,
                                                             rejected=9, recoveries=9, snapshots=70))

    def test_gate_no_business(self):
        cases=dict(pg.cases())["limit-byte"][0]
        for change,same_pid in [(lambda x:x[3].update(tag=False),False),(lambda x:x[3].update(reply=wrap(None)),False),
                                (lambda x:x[3].update(reply=wrap([{"ok":True}])),False),(lambda x:None,True),
                                (lambda x:x[3].update(eof=True),False)]:
            with self.subTest(same_pid=same_pid), self.assertRaises((c.Stop,a.a.Failure)):
                self.run_section(cases,change,observer_pid=41 if same_pid else 42)
            self.assertEqual(self.record["cases"],[])
            self.assertTrue(self.record["reaped"])
            self.assertFalse(any(n and n>=4 for n,_,_ in self.history()))

    def test_stop_no_resend(self):
        ss=dict(pg.cases())
        scenarios=[
            ("multi-rollback",lambda x:x[4]["events"].pop(),lambda r:r,4),
            ("multi-rollback",lambda x:x[4]["reply"].update(structuredContent={"value":1}),lambda r:r,4),
            ("multi-rollback",lambda x:None,lambda r:r+[{"id":31,"label":"先行"}],4),
            ("multi-rollback",lambda x:x[5].update(reply=wrap({"rowsAffected":0})),lambda r:r,5),
            ("multi-commit",lambda x:x[4]["events"][0].update(rows_affected=0),lambda r:r,4),
            ("multi-commit",lambda x:x[4].update(eof=True),lambda r:r,4),
            ("multi-commit",lambda x:x[4].update(reply=wrap(PRODUCT["Password"])),lambda r:r,4),
        ]
        for group,change,rows,last in scenarios:
            with self.subTest(group=group), self.assertRaises((c.Stop,a.a.Failure)):
                self.run_section(ss[group][0],change,rows)
            self.assertEqual([i for i,_,_ in self.history() if i and i>=4],list(range(4,last+1)))
            self.assertIn("diagnostic",self.record)
            self.assertTrue(self.record["reaped"])
            self.assertNotIn(PRODUCT["Password"],json.dumps(self.record))

    def test_deadline_after_send_and_partial_send(self):
        section = dict(pg.cases())["multi-rollback"][0]
        original = a.Session.request
        def short_deadline(io, message, markers, timeout):
            return original(io, message, markers, .4 if message.get("id") == 4 else timeout)
        with mock.patch.object(a.Session, "request", short_deadline), self.assertRaises(a.a.Failure):
            self.run_section(section, lambda x: x[4].update(missing=True))
        self.assertEqual(self.record["cases"][-1]["send_state"], "送信済み")
        self.assertEqual(self.history()[-1][0], 4)
        self.assertTrue(self.record["reaped"])

        real_write = os.write
        partial = set()
        def cut(fd, data):
            if fd in partial:
                raise BrokenPipeError()
            if b'"id": 4' in bytes(data):
                partial.add(fd)
                return real_write(fd, data[:1])
            return real_write(fd, data)
        with mock.patch.object(os, "write", cut), self.assertRaisesRegex(a.a.Failure, "stdin切断"):
            self.run_section(section)
        self.assertEqual(self.record["cases"][-1]["send_state"], "不明")
        self.assertEqual(self.history()[-1][0], 3)
        self.assertFalse(self.record["cases"][-1]["received"])
        self.assertTrue(self.record["reaped"])

    def test_both_same_wrong(self):
        for version in live.VERSIONS:
            with self.assertRaisesRegex(a.a.Failure,"MCP固定期待値"):
                self.run_section(dict(pg.cases())["limit-row"][0],lambda x:x[4].update(reply=wrap([{"id":2}])),
                                 version=version)
            self.assertEqual(self.history()[-1][0],4)


class GateSQL(unittest.TestCase):
    def test_sql_conditions_and_budget(self):
        # 実際に生成したSQLの論理式をSQLiteで評価。PostgreSQL固有関数・OID取得だけを置換する。
        sql=f.gate_sql(PRODUCT)
        self.assertNotIn("unix_socket_directories", sql)
        for src,key in [("(SELECT oid FROM pg_database WHERE datname=current_database())","db_oid"),
                        ("'fixture'::regnamespace::oid","schema_oid"),("'items'::regclass::oid","items_oid"),
                        ("'typed'::regclass::oid","typed_oid")]:
            sql=sql.replace(src,key+"()")
        sql=sql.replace("::oid","").replace("current_user","current_user()")
        sql=sql.replace("/*pid*/0","41").replace("/*observer*/0","42").replace("/*ticket*/'x'","'gate_x'")
        base=dict(current_database=PRODUCT["DB"],current_user=PRODUCT["Role"],current_schema="fixture",
                  cluster_name=PRODUCT["Cluster"],server_version_num="140012",inet_server_addr=None,
                  listen_addresses="",inet_client_addr=None,port="55431",db_oid=101,
                  schema_oid=102,items_oid=103,typed_oid=104,pg_backend_pid=41)
        for key in [None,*base]:
            values=base.copy()
            if key: values[key]="unexpected"
            tags=[]
            with contextlib.closing(sqlite3.connect(":memory:")) as db:
                for k in values:
                    db.create_function(k,0,lambda k=k:values[k])
                db.create_function("current_setting",1,values.get)
                db.create_function("set_config",3,lambda k,v,local:tags.append(v) or v)
                self.assertEqual(db.execute(sql).fetchall(),[] if key else [(1,)])
            self.assertEqual(tags,[] if key else ["gate_x"])
        with tempfile.TemporaryDirectory() as tmp:
            work=Path(tmp)
            f.product_files(work,PRODUCT,"limit-byte")
            self.assertEqual(json.loads((work/"config.json").read_text())["sqlResultLimits"],{"maxBytes":10})
            self.assertEqual(len(b'[{"ok":1}]'),10)
            self.assertEqual((work/"config.json").stat().st_mode & 0o777,0o600)


class Ownership(unittest.TestCase):
    def setUp(self):
        self.cl=c.Cluster({}, {})
        self.addCleanup(shutil.rmtree,self.cl.root,True)
        for p in (self.cl.data,self.cl.sock,self.cl.home):
            p.mkdir(mode=0o700)
            self.cl.dirs[p]=c.directory(p)
        self.cl.sysid="12345"
        self.cl.server=mock.Mock(pid=43)
        self.cl.server.poll.return_value=None
        self.cl.launch_attempted=True
        self.pidfile=self.cl.data/"postmaster.pid"
        self.fields=["43",str(self.cl.data),"1",str(c.PORT),str(self.cl.sock),"","0","ready"]
        self.pidfile.write_text("\n".join(self.fields))
        self.address=self.cl.sock/f".s.PGSQL.{c.PORT}"
        self.address.touch()
        s=mock.patch.object(Path,"is_socket",return_value=True)
        s.start();self.addCleanup(s.stop)
        self.cl.control_id=mock.Mock(return_value="12345")

    def test_owner_refuses_sql_and_stop(self):
        for i in [0,1,3,4,5,7]:
            fields=self.fields.copy(); fields[i]="other"
            self.pidfile.write_text("\n".join(fields))
            with mock.patch.object(self.cl,"run") as admin:
                with self.assertRaises(c.Stop): self.cl.sql("postgres","SELECT 1")
                admin.assert_not_called()
            with self.assertRaises(c.Stop): self.cl.clean()
            self.assertTrue(self.cl.data.is_dir())
            self.cl.server.send_signal.assert_not_called()

    def test_owner_uid_control_and_inode(self):
        self.cl.control_id.return_value="other"
        with self.assertRaises(c.Stop): self.cl.clean()
        self.cl.control_id.return_value="12345"
        with mock.patch.object(os,"getuid",return_value=-1),self.assertRaises(c.Stop):
            self.cl.clean()
        self.cl.data.rename(self.cl.root/"saved")
        self.cl.data.mkdir(mode=0o700)
        with self.assertRaises(c.Stop): self.cl.clean()
        self.cl.server.send_signal.assert_not_called()

    def test_stop_and_delete_failures(self):
        self.cl.server.wait.side_effect=subprocess.TimeoutExpired("owned",1)
        with self.assertRaises(subprocess.TimeoutExpired): self.cl.clean()
        self.assertTrue(self.cl.data.exists())
        self.cl.server.wait.side_effect=None
        def stopped(*_):
            self.pidfile.unlink()
            self.address.unlink()
        self.cl.server.send_signal.side_effect=stopped
        self.cl.server.wait.return_value=0
        with mock.patch.object(shutil,"rmtree",side_effect=OSError()),self.assertRaises(OSError):
            self.cl.clean()
        self.assertTrue(self.cl.data.exists())
        self.assertFalse(self.cl.r.get("removed",False))

    def test_normal_stop(self):
        def stopped(*_):
            self.pidfile.unlink()
            self.address.unlink()
        self.cl.server.send_signal.side_effect=stopped
        self.cl.server.wait.return_value=0
        self.cl.clean()
        self.assertFalse(self.cl.root.exists())
        self.assertTrue(self.cl.r["removed"] and self.cl.r["socket_released"])

    def test_env_and_first_failure(self):
        with mock.patch.dict(os.environ,{"PGDATA":"wrong","PGHOST":"wrong","PGPORT":"5432","PGSERVICE":"wrong",
                                        "PGPASSFILE":"wrong","HOME":"wrong","PGOPTIONS":"wrong"}):
            self.assertEqual(set(c.env(self.cl.home)),{"HOME","PATH","TZ","LC_ALL"})
            self.assertEqual(c.env(self.cl.home)["HOME"],str(self.cl.home))
        record={}
        with self.assertRaisesRegex(c.Stop,"最初"):
            with live.closing(record,mock.Mock(side_effect=c.Stop("後始末未確認"))):
                raise c.Stop("最初")
        self.assertEqual(record["cleanup_failure"],"後始末未確認")


if __name__=="__main__":
    unittest.main()
