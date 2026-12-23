"""実OSパイプの同期点を使う。実PostgreSQLとネットワークは使用しない。"""
import json
from pathlib import Path
import select
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from test_pg_sessions import PEER, PRODUCT, frames, live, pg, f
from cluster import Cluster, Stop


OBSERVER = r'''
import json, sys, time
from pathlib import Path

def write(data):
    sys.stdout.write(data)
    sys.stdout.flush()

def encode(reply):
    return json.dumps(reply) + "\n"

rows = [{"id":1,"label":"日本語"},{"id":2,"label":"山田"}]
for line in sys.stdin:
    req = json.loads(line)
    hdr = {k:req[k] for k in ("id","token","op")}
    op = hdr["op"]
    with Path("requests").open("a") as history:
        print(op, file=history)
    if op == "config":
        mode = req["target"]["case"]
        marker = req["target"]["Password"]
        if mode == "all":
            snapshots = iter(json.loads(Path("snapshots.json").read_text()))
    reply = dict(hdr, pid=55, value=rows if op=="rows" else None)
    if op == "rows":
        if mode == "all": reply["value"]=next(snapshots)
        if mode == "token": reply["token"]="old"
        if mode == "id": reply["id"]=True
        if mode == "old": reply["id"]-=1
        if mode == "pid": reply["pid"]+=1
        if mode == "op": reply["op"]="identity"
        if mode == "extra": reply["other"]=1
        if mode == "duplicate": write(encode(reply)*2); continue
        if mode == "eof": sys.exit(1)
    if op == "close":
        reply.pop("value")
        reply["released"]=True
        write(encode(reply))
        sys.stdin.read()  # 親がclose応答を処理して半閉鎖するまで待つ。
        if mode == "tail-close": write(encode(reply))
        if mode == "tail-fragment": write('{"op":')
        if mode == "tail-secret": write(marker)
        if mode == "exit": sys.exit(1)
        break
    write(encode(reply))
    if mode == "idle-eof" and op == "config":
        break
    if op == "identity" and mode in ("early", "partial"):
        until = time.monotonic()+5
        while not Path("trigger").exists():
            if time.monotonic()>until: sys.exit(1)
            time.sleep(.002)
        line=encode(dict(hdr, op="rows", id=hdr["id"]+1, pid=55, value=rows))
        write(line if mode=="early" else line[:6])
        for later in sys.stdin:
            with Path("requests").open("a") as history:
                print(json.loads(later)["op"], file=history)
            if mode=="partial": write(line[6:])
        break
'''


class ObserverPipes(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.work = Path(temp.name).resolve()
        self.cluster = Mock(home=self.work, root=self.work, markers=[PRODUCT["Password"]])
        self.mock_observer = self.executable("reader", OBSERVER)
        self.product = self.executable("product", PEER)

    def executable(self, name, src):
        path = self.work / name
        path.write_text("#!" + sys.executable + "\n" + src)
        path.chmod(0o700)
        return path

    def observer(self, mode):
        self.record = {}
        return f.Observer(self.mock_observer, self.cluster, dict(PRODUCT, case=mode), self.record)

    def test_rollback_observation_cannot_arrive_before_product_request(self):
        section = dict(pg.cases())["multi-rollback"][0]
        for version in live.VERSIONS:
            for mode in ("early","partial"):
                for rep in range(3):
                    with self.subTest(version=version, mode=mode, rep=rep):
                        for name in ("history","requests","trigger"):
                            (self.work / name).unlink(missing_ok=True)
                        plan = frames(section, self.work, version, PRODUCT, 41)
                        (self.work / "frames.json").write_text(json.dumps(plan))
                        obs = self.observer(mode)
                        def product_pid(cluster, target, ticket=None):
                            history = self.work / "history"
                            if not history.exists():
                                return None
                            if ticket:
                                (self.work/"trigger").touch()
                                self.assertTrue(select.select([obs.child.stdout], [], [], 5)[0])
                                self.assertFalse(any((r[0] or 0)>=4 for r in map(json.loads,history.read_text().splitlines())))
                            return 41
                        session = {}
                        with patch.object(live,"product_pid",product_pid), self.assertRaisesRegex(Stop,"未割当て"):
                            live.run_session(self.cluster,self.product,version,PRODUCT,obs,section,self.work,session)
                        with self.assertRaises(Stop):
                            obs.close()
                        self.assertEqual(session["cases"][0]["send_state"],"未送信")
                        self.assertFalse(session["cases"][0]["received"])
                        self.assertNotIn("diagnostic", session)
                        self.assertTrue(session["reaped"] and self.record["reaped"])
                        self.assertFalse(self.record["released"])
                        self.assertEqual((self.work/"requests").read_text().splitlines(),["config","identity"])
                        self.assertEqual([r[0] for r in map(json.loads,(self.work/"history").read_text().splitlines())],
                                         [1,None,2,3])

    def test_close_checks_trailing_stdout_eof_and_exit(self):
        for mode in ("normal","tail-close","tail-fragment","tail-secret","exit"):
            with self.subTest(mode=mode):
                obs = self.observer(mode)
                if mode == "normal":
                    obs.close()
                else:
                    with self.assertRaises((Stop,f.a.a.Failure)):
                        obs.close()
                self.assertTrue(self.record["reaped"])
                self.assertEqual(self.record["released"], mode=="normal")
                self.assertEqual(self.record["stream_complete"], mode in ("normal","exit"))
                self.assertEqual(self.record.get("privacy")=="FAIL", mode=="tail-secret")
                self.assertNotIn(PRODUCT["Password"],json.dumps(self.record))

    def test_normal_both_versions_with_observer_pipes(self):
        def group(cluster, helper, binary, version, name, sections, db, record):
            result = []
            target = dict(PRODUCT, DB=db)
            for cases in sections:
                for name in ("history", "tag"):
                    (self.work/name).unlink(missing_ok=True)
                (self.work/"frames.json").write_text(json.dumps(frames(cases,self.work,version,target,41)))
                (self.work/"snapshots.json").write_text(json.dumps([pg.plan.rows(case.state) for case in cases]))
                observer = self.observer("all")
                def pid(cluster, target, ticket=None):
                    if not (self.work/"history").exists():
                        return None
                    if ticket:
                        self.assertEqual((self.work/"tag").read_text(), ticket)
                    return 41
                session = {}
                with patch.object(live,"product_pid",pid), live.closing(self.record,observer.close):
                    result.extend(live.run_session(cluster,self.product,version,target,observer,cases,self.work,session))
                record["sessions"].append(session)
                requests = self.record["requests"]
                self.assertEqual([r["op"] for r in requests], ["config","identity"]+["rows"]*len(cases)+["close"])
                self.assertEqual([r["id"] for r in requests], list(range(1,len(requests)+1)))
                self.assertTrue(all(r["response_valid"] and r["received"] for r in requests))
                self.assertTrue(self.record["released"] and self.record["reaped"] and session["eof"])
            return result

        report = {"groups":[]}
        with patch.object(live,"group_run",group):
            live.compare(self.cluster,None,[self.product,self.product],report)
        self.assertEqual(len(report["groups"]),26)
        for version in live.VERSIONS:
            self.assertEqual(report["totals"][version], dict(starts=23,gates=23,business=70,normal=61,
                                                             rejected=9,recoveries=9,snapshots=70))

    def test_malformed_response_stops_requests(self):
        for mode in ("token","id","old","pid","op","extra","duplicate","eof"):
            with self.subTest(mode=mode):
                (self.work/"requests").unlink(missing_ok=True)
                obs = self.observer(mode)
                with self.assertRaises((Stop,f.a.a.Failure)):
                    obs.call("rows")
                failed = self.record["requests"][-1]
                self.assertEqual((failed["send_state"],failed["received"],failed["response_valid"]),
                                 ("送信済み",mode!="eof",False))
                with self.assertRaises(Stop):
                    obs.call("rows")
                self.assertEqual(self.record["requests"][-1]["send_state"],"未送信")
                with self.assertRaises(Stop):
                    obs.close()
                self.assertFalse(self.record["released"])
                self.assertEqual((self.work/"requests").read_text().splitlines(),["config","rows"])

    def test_pre_send_buffer_and_eof(self):
        for mode in ("buffer","idle-eof"):
            (self.work/"requests").unlink(missing_ok=True)
            obs = self.observer(mode)
            if mode == "buffer":
                obs.buffer.extend(b'{"')
            else:
                obs.child.wait(timeout=5)
            with self.assertRaises(Stop):
                obs.call("rows")
            self.assertEqual(self.record["requests"][-1]["send_state"], "未送信")
            with self.assertRaises(Stop):
                obs.close()
            self.assertTrue(self.record["reaped"])
            self.assertFalse(self.record["released"])
            self.assertEqual((self.work/"requests").read_text().splitlines(), ["config"])


class FinalCleanup(unittest.TestCase):
    def invoke(self, fault):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            store = root/"NyanQL-stage04-efb9386"
            store.mkdir()
            def perform(opts, report, dest):
                cl = Cluster({},report["cluster"])
                def cleanup():
                    cl.clean()
                    if fault in ("oserror","first-and-cleanup"): raise OSError()
                    if fault=="interrupt": raise KeyboardInterrupt()
                with live.closing(cl.r,cleanup):
                    if fault in ("first","first-and-cleanup"): raise Stop("最初の業務不一致")
                    if fault=="admin":
                        cl.tools["pg_controldata"]=Path("/usr/bin/true")
                        wait=subprocess.Popen.wait
                        def interrupt_record(proc,*args,**kwargs):
                            if kwargs.get("timeout")==5: raise OSError()
                            return wait(proc,*args,**kwargs)
                        with patch.object(subprocess.Popen,"wait",interrupt_record):
                            cl.run("pg_controldata",[])
            args=["compare","--reviewed-commit","x","--baseline","x","--go","x","--module-cache","x"]
            with patch.object(live.pwd,"getpwuid",return_value=SimpleNamespace(pw_dir=str(root))), \
                    patch.object(live,"perform",perform),patch.object(sys,"argv",args),patch("builtins.print"):
                rc=live.main()
            return rc,json.loads(next(store.glob("*/result.json")).read_text())

    def test_fault_after_removal_or_before_reap_record(self):
        for fault in ("normal","oserror","interrupt","admin","first","first-and-cleanup"):
            with self.subTest(fault=fault):
                rc,r=self.invoke(fault)
                self.assertEqual(rc,int(fault!="normal"))
                self.assertTrue(r["cluster"]["removed"])
                self.assertEqual(r["cleanup"],"確認済み" if fault in ("normal","first") else "未確認")
                if fault.startswith("first"): self.assertEqual(r["first_failure"],"最初の業務不一致")
                if fault=="admin":
                    child,=r["cluster"]["admin_children"]
                    self.assertEqual((child["launch"],child["reaped"]),("起動済み",False))
                if fault=="interrupt": self.assertEqual(r["first_failure"],"中断")

    def test_evidence_requires_exact_types(self):
        process=dict(launch="起動済み",pid=11,reaped=True,exit=0)
        close=dict(op="close",send_state="送信済み",received=True,response_valid=True)
        observer=dict(process,stream_complete=True,released=True,forced=False,requests=[close])
        group=dict(observer=observer,independent_driver=dict(launch="未起動"),sessions=[dict(process,forced=False)])
        cluster=dict(server=process.copy(),postmaster_pid=11,server_exit=0,server_reaped=True,
                     stop_owner_match=True,stopped_system_match=True, admin_children=[process.copy()],
                     removed=True,socket_released=True,secret_files_removed=True,credentials_removed=True)
        report=dict(cluster=cluster,groups=[group])
        self.assertTrue(live.cleanup_confirmed(report))
        for obj in (cluster,cluster["server"],cluster["admin_children"][0],observer,close,group["sessions"][0]):
            for k,v in obj.copy().items():
                if type(v) is not bool: continue
                wrong = (None,1,"true") if k=="forced" and obj is group["sessions"][0] else (None,1,"true",not v)
                for bad in wrong:
                    with patch.dict(obj,{k:bad}): self.assertFalse(live.cleanup_confirmed(report),(k,bad))
                del obj[k]
                self.assertFalse(live.cleanup_confirmed(report),k)
                obj[k]=v
        for key in ("observer","independent_driver","sessions"):
            with patch.dict(group):
                del group[key]
                self.assertFalse(live.cleanup_confirmed(report))
        for state,valid in (("未起動",True),("起動失敗",True),("起動確認中",False)):
            with patch.dict(group,independent_driver=dict(launch=state)):
                self.assertEqual(live.cleanup_confirmed(report),valid)
        with patch.dict(cluster,cleanup_failure="未確認"):
            self.assertFalse(live.cleanup_confirmed(report))
