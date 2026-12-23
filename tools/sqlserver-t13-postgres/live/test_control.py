"""制御プロセス・診断の異常対照。管理コマンドの代わりに専用の模擬子を使用する。"""
import json
from pathlib import Path
import stat
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

import cluster as c
import compare_live as live
import fixture as f
from test_pg_sessions import PRODUCT


class Management(unittest.TestCase):
    def test_startup_commands_and_guards(self):
        # initdb、postgres、pg_controldata、psqlはいずれも実行しない。
        with tempfile.TemporaryDirectory() as tmp:
            tools={k:Path(tmp)/k for k in ("initdb","postgres","pg_controldata","psql")}
            cl=c.Cluster(tools,{})
            self.addCleanup(c.shutil.rmtree,cl.root,True)
            def command(name,args,**kwargs):
                if name=="initdb":
                    self.assertEqual(args[1],cl.data)
                    self.assertIn("--auth-local=scram-sha-256",args)
                    self.assertIn("--encoding=UTF8",args)
                    self.assertNotIn(cl.pw,str(args))
                    (cl.data/"pg_hba.conf").touch()
                elif name=="pg_controldata":
                    return "Database system identifier: 321"
                elif name=="psql":
                    self.assertTrue(kwargs["auth"])
                    script=kwargs["data"].decode()
                    self.assertLess(script.index("pg_control_system()"),script.index("REVOKE"))
                    for test in (str(cl.data),f"current_setting('unix_socket_directories')='{cl.sock}'",
                                 cl.cluster,"inet_server_addr() IS NULL","321","140012"):
                        self.assertIn(test,script)
                    self.assertIn("-qAtw",args)
                    self.assertNotIn(cl.pw,str(args))
                return ""
            def server(argv,**kw):
                settings=dict(item.split("=",1) for item in argv if isinstance(item,str) and "=" in item)
                self.assertEqual((settings["listen_addresses"],settings["port"],settings["unix_socket_directories"]),
                                 ("",str(c.PORT),str(cl.sock)))
                self.assertEqual(settings["password_encryption"],"scram-sha-256")
                self.assertEqual(set(kw["env"]),{"HOME","LC_ALL","TZ","PATH"})
                self.assertNotIn(cl.pw,str(argv))
                (cl.data/"postmaster.pid").write_text("\n".join(["123",str(cl.data),"0",str(c.PORT),
                                                               str(cl.sock),"","","ready"]))
                (cl.sock/f".s.PGSQL.{c.PORT}").touch()
                return mock.Mock(pid=123,**{"poll.return_value":None})
            with mock.patch.object(cl,"run",side_effect=command),mock.patch.object(subprocess,"Popen",side_effect=server), \
                    mock.patch.object(Path,"is_socket",return_value=True):
                cl.start()
            self.assertEqual((cl.data/"pg_hba.conf").read_text().splitlines(),["local all all scram-sha-256"])
            self.assertEqual(stat.S_IMODE((cl.home/"admin.pass").stat().st_mode),0o600)
            self.assertNotIn(cl.pw,json.dumps(cl.r))

    def test_ddl_privileges_and_ownership(self):
        sqls=[]
        def capture(db,sql):
            sqls.append(sql)
            if "FROM pg_roles" in sql: return "t"
            return "[11,12,13,14]"
        cluster=mock.Mock(markers=[],sock="/private/tmp/t13b-test/s",cluster=PRODUCT["Cluster"])
        cluster.sql.side_effect=capture
        p,o=f.make_target(cluster,"t13_b01")
        self.assertEqual(p["OIDs"],o["OIDs"])
        self.assertEqual((p["Role"],o["Role"]),("t13_b01_p","t13_b01_r"))
        self.assertNotEqual(p["Password"],o["Password"])
        self.assertIn("REVOKE ALL ON DATABASE t13_b01 FROM PUBLIC",sqls[0])
        self.assertIn("REVOKE ALL ON SCHEMA public",sqls[1])
        self.assertIn("GRANT INSERT,UPDATE,DELETE ON fixture.items TO t13_b01_p;",sqls[1])
        # 権限照合に失敗すれば、後のOID確認、製品起動、業務SQLには到達しない。
        cluster.sql.side_effect=["","","f"]
        with self.assertRaisesRegex(c.Stop,"専用権限"):
            f.make_target(cluster,"t13_b01")

    def test_space_time_and_init_uncertainty(self):
        cl=c.Cluster({}, {})
        self.addCleanup(c.shutil.rmtree,cl.root,True)
        with mock.patch.object(c.shutil,"disk_usage",return_value=mock.Mock(free=0)),self.assertRaises(c.Stop):
            cl.check()
        with mock.patch.object(c,"footprint",return_value=c.GIB+1),self.assertRaises(c.Stop):
            cl.check()
        cl.deadline=0
        with self.assertRaisesRegex(c.Stop,"期限"): cl.check()
        cl.init_uncertain=True
        with self.assertRaises(c.Stop): cl.clean()
        self.assertTrue(cl.root.exists())

    def test_credentials_on_unconfirmed_shutdown(self):
        cl=c.Cluster({}, {})
        self.addCleanup(c.shutil.rmtree,cl.root,True)
        cl.home.mkdir(mode=0o700)
        cl.secret(cl.home/"test.pass","private")
        cl.launch_attempted=True
        with self.assertRaises(c.Stop): cl.clean()
        self.assertFalse((cl.home/"test.pass").exists())
        self.assertTrue(cl.root.exists())
        self.assertFalse(cl.r.get("removed",False))

    def test_observer_process(self):
        src=r"""
import json,sys
for line in sys.stdin:
    req=json.loads(line)
    op=req["op"]
    hdr={k:req[k] for k in ("id","token","op")}
    if op=="config": cfg=req["target"]
    if op=="close":
        print(json.dumps(dict(hdr,pid=55,released=True)),flush=True)
        sys.exit(0)
    v=None if op in ("identity","config") else [{"id":1,"label":"日本語"}]
    if op=="rows":
        if cfg["case"]=="pid": pid=True
        else: pid=55
        if cfg["case"]=="secret": v[0]["label"]=cfg["Password"]
        if cfg["case"]=="shape": v=True
        if cfg["case"]=="eof": sys.exit(1)
    else: pid=55
    print(json.dumps(dict(hdr,pid=pid,value=v)),flush=True)
"""
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp)
            exe=root/"peer"
            exe.write_text("#!"+sys.executable+"\n"+src)
            exe.chmod(0o700)
            cluster=mock.Mock(home=root,root=root,markers=[PRODUCT["Password"]])
            for mode in ("normal","pid","secret","shape","eof"):
                r={}
                obs=f.Observer(exe,cluster,dict(PRODUCT,case=mode),r)
                if mode=="normal":
                    self.assertEqual(obs.call("rows"),[{"id":1,"label":"日本語"}])
                    obs.close()
                    self.assertTrue(r["released"])
                else:
                    with self.assertRaises((c.Stop,f.a.a.Failure)): obs.call("rows")
                    self.assertFalse(obs.synced)
                    with self.assertRaises(c.Stop): obs.call("rows")
                    with self.assertRaises(c.Stop): obs.close()
                    self.assertFalse(r.get("released",False))
                self.assertTrue(r["reaped"])
                self.assertNotIn(PRODUCT["Password"],json.dumps(r))

    def test_report_privacy(self):
        data = {"field":PRODUCT["Password"]}
        with self.assertRaisesRegex(f.a.a.Failure,"privacy"):
            with live.report_privacy(data,[PRODUCT["Password"]]):
                pass
        self.assertNotIn(PRODUCT["Password"],str(data))
        self.assertEqual((data["privacy"],data["cleanup"]),("FAIL","未確認"))
        for first, expected in [("最初の失敗", "最初の失敗"), (PRODUCT["Password"], "privacy")]:
            data = {"sample": PRODUCT["Password"]}
            with self.assertRaisesRegex((c.Stop, f.a.a.Failure), expected):
                with live.report_privacy(data, [PRODUCT["Password"]]):
                    raise c.Stop(first)
            self.assertEqual(data["privacy"], "FAIL")
            self.assertNotIn(PRODUCT["Password"], str(data))

    def test_type_metadata_and_safe_difference(self):
        types=f.native_types()
        self.assertEqual(len(types),14)
        self.assertEqual(types[3],dict(name="n",db="INT4",scan="int32",go="int64",value=-2))
        self.assertEqual(types[5]["value"],"1.2500")
        for i,row in enumerate(types):
            for key in row:
                bad=list(types)
                bad[i]=dict(row,**{key:"other-private-value"})
                diff=live.difference(types,bad)
                self.assertEqual(diff["path"],f"$[{i}].{key}")
                self.assertNotIn("other-private-value",str(diff))
