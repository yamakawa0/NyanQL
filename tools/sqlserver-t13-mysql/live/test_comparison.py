"""実DB用の親と、別プロセスの模擬製品・観測器をOSパイプで試験する。"""
import dataclasses
import json
import os
from pathlib import Path
import sys
import tempfile
import selectors
import subprocess
import time
import unittest
from unittest import mock

import compare_real as live
from common import a, c1, groups, public, Stop
from fixture_mysql import DUP, MyObserver, gate_sql, native_types, product_id
from test_pg_sessions import PEER, frames as pg_frames, wrap

UUID = "12345678-1234-1234-1234-123456789abc"
SECRET = "a"*48
READER = """
import sys, json
from pathlib import Path
values=json.loads(Path('samples').read_text())
rows=iter(values['rows'])
for line in sys.stdin:
    q=json.loads(line)
    op=q['op']
    head={k:q[k] for k in ('id','op','token')}
    head['pid']=42
    if op=='close':
        print(json.dumps(dict(head,released=True)),flush=True)
        sys.stdin.read()
        break
    value=next(rows) if op=='rows' else values.get(op)
    print(json.dumps(dict(head,value=value)),flush=True)
"""


class Comparison(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.product = self.script("product", PEER)
        self.reader = self.script("reader", READER)
        self.instance = mock.Mock(home=self.root, root=self.root, markers=[SECRET], uuid=UUID)
        self.instance.secret.side_effect = lambda p,s:p.write_text(s)
        self.original = live.run_session
        self.pid = 41
        self.last = None
        self.path = None
        self.mutate = lambda case, frames:None
        self.tag_missing = False

    def script(self, name, body):
        p = self.root/name
        p.write_text("#!"+sys.executable+"\n"+body)
        p.chmod(0o700)
        return p

    def samples(self, rows):
        (self.root/"samples").write_text(json.dumps(dict(rows=rows, types=native_types(), duplicate=DUP)))

    def target(self, db):
        return [dict(DB=db, Role=db+"_"+suffix, UUID=UUID, Password=SECRET) for suffix in ("p","r")]

    def section(self, cl, binary, version, target, obs, cases, work, record):
        self.last, self.path = record, work
        # 実測依存の接続IDには製品照合側と同じ合成セッション番号を与える。
        fixed = [dataclasses.replace(c, op="mysql_identity", want=public(c.route,[dict(
            db=target["DB"],engine="8.3.0",session_id=self.pid)])) if c.op=="engine" else c for c in cases]
        frames = pg_frames(fixed, work, version, target, self.pid)
        self.mutate(cases, frames)
        (work/"frames.json").write_text(json.dumps(frames))
        (work/"tag").unlink(missing_ok=True)
        def discover(instance, t, os_pid=None, ticket=None):
            if os_pid is None:
                return None
            if ticket:
                if self.tag_missing or not (work/"tag").exists() or (work/"tag").read_text()!=ticket:
                    return None
            return self.pid
        with mock.patch.object(live, "product_id", discover):
            return self.original(cl,binary,version,target,obs,cases,work,record)

    def test_both_versions(self):
        actual_group = live.group_run
        def group(cl, helper, binary, version, name, sections, db, record):
            seed = c1.plan.rows(c1.plan.SEED)
            self.samples([seed]*(2 if name=="read-child" else 1) +
                         [c1.plan.rows(c.state) for section in sections for c in section])
            return actual_group(cl, helper, binary, version, name, sections, db, record)
        report = dict(groups=[])
        with mock.patch.object(live,"run_session",self.section), mock.patch.object(live,"group_run",group), \
                mock.patch.object(live,"target_setup",side_effect=lambda cl,db:self.target(db)):
            live.compare(self.instance,self.reader,(self.product,self.product),report)
        self.assertEqual(len(report["groups"]),26)
        for version in live.VERSIONS:
            self.assertEqual(report["totals"][version],dict(groups=13,starts=23,initializations=23,gates=23,business=76,normal=67,
                                                          rejected=9,recoveries=9,snapshots=76))
        for g in report["groups"]:
            self.assertTrue(g["observer"]["released"] and g["observer"]["stream_complete"] and g["observer"]["reaped"])
            for s in g["sessions"]:
                self.assertTrue(s["gate_match"] and s["eof"] and s["reaped"] and not s["forced"])
                self.assertEqual((s["exit"],s["gate"]["id"]), (0,3))
                self.assertEqual([c["id"] for c in s["cases"]],list(range(4,len(s["cases"])+4)))
        self.assertNotIn(SECRET,json.dumps(report))

    def exercise(self, group, change=lambda f:None, rows=None, version=None):
        cases = dict(groups())[group][0]
        self.samples(rows if rows is not None else [c1.plan.rows(c.state) for c in cases]*2)
        product, reader = self.target("t13_b01")
        self.mutate = lambda cases,frames: change(frames)
        obs = MyObserver(self.reader,self.instance,reader,{})
        with live.closing(obs.r,obs.close):
            return self.section(self.instance,self.product,version or live.VERSIONS[0],product,obs,cases,self.root,{})

    def test_bad_gate(self):
        for body, tag in ((wrap([{"ok":True}]),False),(wrap(None),False),(wrap([{"ok":1}]),True)):
            self.tag_missing = tag
            with self.subTest(tag=tag,body=body), self.assertRaises((Stop,a.a.Failure)):
                self.exercise("limit-byte",lambda f:f[3].update(reply=body))
            self.assertEqual(self.last["cases"],[])
            self.assertFalse(self.last["gate_match"])
            self.assertTrue(self.last["reaped"])
            self.assertEqual(json.loads((self.root/"history").read_text().splitlines()[-1])[0],3)

    def test_failures(self):
        def excess(f):
            f[4]["reply"]["structuredContent"] = {"value":1}
        defects = [
            ("multi-commit",lambda f:f[4]["events"][0].update(rows_affected=0),None,4),
            ("multi-rollback",lambda f:f[4]["events"][-1].update(message="別原因"),None,4),
            ("multi-rollback",excess,None,4),
            ("multi-rollback",lambda f:None,[[{"id":31,"label":"先行"}]]*2,4),
            ("multi-rollback",lambda f:f[5].update(reply=wrap({"rowsAffected":0})),None,5),
            ("multi-commit",lambda f:f[4].update(eof=True),None,4),
            ("multi-commit",lambda f:f[4].update(reply=wrap(SECRET)),None,4),
        ]
        for group,change,rows,last in defects:
            with self.subTest(group=group,last=last), self.assertRaises((Stop,a.a.Failure)):
                self.exercise(group,change,rows)
            self.assertEqual(self.last["cases"][-1]["id"],last)
            self.assertEqual(json.loads((self.root/"history").read_text().splitlines()[-1])[0],last)
            self.assertTrue(self.last["reaped"])
            self.assertNotIn(SECRET,json.dumps(self.last))

    def test_bind_unexpected_error_stops(self):
        failure = {"isError":True, "content":[{"type":"text", "text":"Tool execution failed"}]}
        for group in ("read-child", "read-direct"):
            with self.subTest(group=group), self.assertRaisesRegex(a.a.Failure, "^tool content$"):
                self.exercise(group, lambda frames: frames[5].update(reply=failure))
            step = self.last["cases"][-1]
            self.assertEqual((step["case"], step["route"], step["id"], step["send_state"], step["received"]),
                             ("C02-bind", group[5:], 5, "送信済み", True))
            size = 236 if group == "read-child" else 237
            self.assertEqual((step["frame_bytes"], step["sent_bytes"]), (size, size))
            self.assertEqual(step["response_diagnosis"], dict(is_error="true", fixed_mcp_error=True,
                             structured_content="欠落", sql_error_number="未確認", sql_error_cause="未確認"))
            self.assertEqual(self.last["first_failure"], "tool content")
            self.assertTrue(self.last["reaped"])
            self.assertEqual(self.last["diagnostic"], c1.plan.rows(c1.plan.SEED))
            self.assertEqual([json.loads(line)[0] for line in (self.root/"history").read_text().splitlines()],
                             [1, None, 2, 3, 4, 5])
            self.assertNotIn("Tool execution failed", json.dumps(step))
            self.assertNotIn(SECRET, json.dumps(self.last))

    def test_response_diagnosis_records_only_categories(self):
        fixed = {"isError":True, "content":[{"type":"text", "text":"Tool execution failed"}]}
        for present, flag, label in ((True, True, "true"), (True, False, "false"), (True, 1, "型不一致"),
                                     (True, None, "型不一致"), (False, None, "欠落")):
            reply = dict(fixed, isError=flag)
            if not present:
                del reply["isError"]
            for patch, shape in (({}, "欠落"), ({"structuredContent":None}, "null"),
                                 ({"structuredContent":SECRET}, "型不一致"), ({"structuredContent":{}}, "オブジェクト")):
                diagnosis = live.response_diagnosis({**reply, **patch})
                self.assertEqual(diagnosis["is_error"], label)
                self.assertEqual(diagnosis["fixed_mcp_error"], flag is True and not patch)
                self.assertEqual(diagnosis["structured_content"], shape)
                self.assertNotIn(SECRET, json.dumps(diagnosis))
        for patch in ({"other":1}, {"content":fixed["content"]*2}, {"content":[{"type":"text","text":SECRET}]}):
            self.assertFalse(live.response_diagnosis({**fixed, **patch})["fixed_mcp_error"])

    def test_both_wrong(self):
        for version in live.VERSIONS:
            with self.assertRaises(a.a.Failure):
                self.exercise("schema",lambda f:f[5].update(reply=wrap([{"id":2,"label":"日本語"}])),version=version)
            self.assertEqual(self.last["cases"][-1]["id"],5)

    def test_partial_product_request(self):
        # 読まない子の実パイプを満たし、完全な改行フレームを渡す前の期限を検査する。
        with subprocess.Popen([sys.executable, "-c", "import time; time.sleep(5)"],
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE) as child:
            try:
                with selectors.DefaultSelector() as sel:
                    io = live.ProductSession(child, sel, [])
                    step = io.mutation_row = {"send_state":"未送信"}
                    with self.assertRaisesRegex(a.a.Failure, "時間上限"):
                        io.send({"payload": "x" * (2**21)}, time.monotonic() + 0.3)
                    self.assertEqual(step["send_state"], "部分送信")
                    self.assertGreater(step["sent_bytes"], 0)
                    self.assertLess(step["sent_bytes"], step["frame_bytes"])
            finally:
                child.kill()
                child.wait(timeout=3)

    def test_timeout(self):
        original = a.Session.request
        def deadline(io, msg, markers, timeout):
            return original(io,msg,markers,.3 if msg.get("id")==4 else timeout)
        with mock.patch.object(a.Session,"request",deadline),self.assertRaises(a.a.Failure):
            self.exercise("multi-rollback",lambda f:f[4].update(missing=True))
        self.assertEqual(self.last["cases"][-1]["send_state"],"送信済み")
        self.assertTrue(self.last["reaped"])

    def test_product_socket_and_ticket(self):
        cl = mock.Mock()
        t = self.target("t13_b01")[0]
        with mock.patch("fixture_mysql.tcp_names",return_value=["127.0.0.1:1234->127.0.0.1:55432"]):
            for output,lock,ok in (("23\t127.0.0.1:1234\tt13_b01","23",True),
                    ("23\t127.0.0.1:1235\tt13_b01","23",False),("23\t127.0.0.1:1234\twrong","23",False),
                    ("23\t127.0.0.1:1234\tt13_b01","24",False),("","",False)):
                cl.sql.side_effect=[output,lock]
                if ok:
                    self.assertEqual(product_id(cl,t,123,"gate_test"),23)
                else:
                    with self.assertRaises(Stop):
                        product_id(cl,t,123,"gate_test")
        sql = gate_sql(t)
        self.assertTrue(all(k in sql for k in ("CURRENT_USER()", "CONNECTION_ID()", "GET_LOCK(", "@@server_uuid", "THEN")))
        self.assertEqual(len(a.encoded([{"ok":1}]).encode()),10)

    def test_observer_send_evidence(self):
        _, target = self.target("t13_b01")
        self.samples([])
        write = os.write
        for partial in (False, True):
            record = {}
            obs = MyObserver(self.reader, self.instance, target, record)
            def inject(fd, frame):
                if partial:
                    return write(fd, frame[:5])
                raise BrokenPipeError()
            with self.subTest(partial=partial), self.assertRaises(Stop):
                with live.closing(record, obs.close), mock.patch("fixture_mysql.os.write", inject):
                    obs.call("identity")
            self.assertEqual([s["op"] for s in record["requests"]], ["config", "identity"])
            self.assertEqual(record["requests"][-1]["send_state"], "部分送信" if partial else "未送信")
            self.assertEqual(record["requests"][-1]["sent_bytes"], 5 if partial else 0)
            self.assertFalse(record["released"])
            self.assertTrue(record["reaped"])

    def test_observer_invalid_before_next_request(self):
        _,t = self.target("t13_b01")
        for fault in ("early","partial","stderr","id","metadata","trailing"):
            body=READER.replace('print(json.dumps(dict(head,value=value)),flush=True)', '''
    if op=='rows' and FAULT=='id': head['id']=True
    if op=='types' and FAULT=='metadata': value[0]['go']='string'
    print(json.dumps(dict(head,value=value)),flush=True)
    if op=='config' and FAULT in ('early','partial','stderr'):
        if FAULT=='stderr': print("unexpected",file=sys.stderr,flush=True)
        else: print('{' if FAULT=='partial' else '{}',end='' if FAULT=='partial' else '\\n',flush=True)
        Path('ready').touch()
'''.replace('FAULT',repr(fault)))
            if fault=="trailing":
                body=body.replace('sys.stdin.read()', 'sys.stdin.read(); print("{}",flush=True)')
            (self.root/"ready").unlink(missing_ok=True)
            self.samples([c1.plan.rows(c1.plan.SEED)])
            reader=self.script("bad-reader",body)
            rec={}
            with self.subTest(fault=fault),self.assertRaises((Stop,a.a.Failure)):
                obs=MyObserver(reader,self.instance,t,rec)
                with live.closing(rec,obs.close):
                    if fault in ("early","partial","stderr"):
                        until=time.monotonic()+2
                        while not (self.root/"ready").exists() and time.monotonic()<until:
                            time.sleep(.002)
                    obs.call("types" if fault=="metadata" else "rows")
            self.assertFalse(rec["released"])
            self.assertTrue(rec["reaped"])
            if fault in ("early","partial","stderr"):
                self.assertTrue(all(q["send_state"]=="未送信" for q in rec["requests"][1:]))
