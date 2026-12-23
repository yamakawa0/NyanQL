"""管理・停止・後始末の対照。MySQLコマンドは実行しない。"""
import contextlib
import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

import compare_real as live
import fixture_mysql as fixture
import instance as m
from common import GIB, Stop

UUID = "12345678-1234-1234-1234-123456789abc"
SERVER = """
import os, signal, socket, sys, time
from pathlib import Path
root = Path.cwd()
args=sys.argv[1:]
assert args[0]=='--no-defaults'
assert '--persisted-globals-load=OFF' in args and '--skip-log-bin' in args
assert os.environ['HOME']==str(root/'home') and 'MYSQL_PWD' not in os.environ
if '--initialize' in args:
    assert '--initialize-insecure' not in args and '--skip-networking' in args
    (root/'data/auto.cnf').write_text('[auto]\\nserver-uuid=12345678-1234-1234-1234-123456789abc\\n')
    sys.exit(0)
assert '--port=55432' in args and '--bind-address=127.0.0.1' in args and '--mysqlx=OFF' in args
assert '--skip-name-resolve' in args and '--performance-schema=ON' in args
assert '--init-file='+str(root/'once.sql') in args
s=socket.socket(socket.AF_UNIX)
s.bind(str(root/'mysql.sock'))
def stop(*_):
    s.close()
    (root/'mysql.sock').unlink()
    (root/'pid').unlink()
    (root/'mysql.sock.lock').unlink()
    sys.exit(0)
signal.signal(signal.SIGTERM,stop)
(root/'mysql.sock.lock').write_text(str(os.getpid()))
(root/'pid').write_text(str(os.getpid()))
while True: time.sleep(.05)
"""
CLIENT = """
import os,sys
from pathlib import Path
root=Path.cwd()
args=sys.argv[1:]
assert args[0]=='--defaults-file='+str(root/'admin.cnf')
assert '--no-login-paths' in args and '--skip-reconnect' in args
assert '--socket='+str(root/'mysql.sock') in args and '--protocol=SOCKET' in args
assert 'MYSQL_PWD' not in os.environ
q=sys.stdin.read()
assert q.index('PREPARE ownership') < q.index('DEALLOCATE PREPARE')
assert all(k in q for k in ('@@datadir','@@server_uuid','@@pid_file','CURRENT_USER()'))
print('0')
"""


class Management(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        tools = {}
        for name, body in (("mysqld",SERVER),("mysql",CLIENT)):
            p = Path(tmp.name)/name
            p.write_text("#!"+sys.executable+"\n"+body)
            p.chmod(0o700)
            tools[name] = p
        self.cl = m.Instance(tools,{})
        self.addCleanup(self.release_test_files)
        stack = contextlib.ExitStack()
        self.addCleanup(stack.close)
        self.port = stack.enter_context(mock.patch.object(m,"port_free"))
        self.sockets = stack.enter_context(mock.patch.object(m,"tcp_names", return_value=["127.0.0.1:55432"]))
        stack.enter_context(mock.patch.object(m,"memory_available",return_value=2*GIB))
        stack.enter_context(mock.patch.object(m.shutil,"disk_usage",return_value=mock.Mock(free=3*GIB)))

    def release_test_files(self):
        # 失敗した対照を含めテスト用Python子だけを回収する。
        child = self.cl.server
        if child is not None and child.poll() is None:
            child.kill()
            child.wait(timeout=5)
        if self.cl.root.exists():
            shutil.rmtree(self.cl.root)

    def test_normal_instance(self):
        with mock.patch.dict(os.environ, {"MYSQL_PWD":"synthetic-parent-only"}):
            self.cl.start()
        self.assertEqual(self.cl.r["uuid"],UUID)
        for file in (self.cl.auth,self.cl.init):
            self.assertEqual(stat.S_IMODE(file.stat().st_mode),0o600)
        self.cl.clean()
        self.assertFalse(self.cl.root.exists())
        report=dict(cluster=self.cl.r,groups=[])
        self.assertTrue(live.cleanup_ok(report))
        self.assertTrue(all(r["reaped"] and r["exit"]==0 for r in self.cl.r["admin_children"]))
        self.assertEqual(self.cl.r["server"]["exit"],0)
        self.assertNotIn(self.cl.password,json.dumps(report))
        for field in ("stop_owner_match","listener_released","credentials_removed","removed"):
            with mock.patch.dict(self.cl.r,{field:False}):
                self.assertFalse(live.cleanup_ok(report))
        with mock.patch.dict(self.cl.r["server"],{"reaped":False}):
            self.assertFalse(live.cleanup_ok(report))

    def test_uuid_first_written_at_start(self):
        server = self.cl.tools["mysqld"]
        script = server.read_text()
        write = next(line for line in script.splitlines() if "data/auto.cnf" in line)
        server.write_text(script.replace(write+"\n", "").replace("s=socket.socket", write.strip()+"\ns=socket.socket"))
        self.cl.start()
        self.assertEqual(self.cl.r["uuid"], UUID)
        self.cl.clean()
        self.assertTrue(live.cleanup_ok(dict(cluster=self.cl.r, groups=[])))

    def test_low_resources_and_conflict(self):
        for free, mem in ((GIB,2*GIB),(3*GIB,GIB-1)):
            with self.subTest(free=free),mock.patch.object(m.shutil,"disk_usage",return_value=mock.Mock(free=free)), \
                    mock.patch.object(m,"memory_available",return_value=mem),self.assertRaises(Stop):
                self.cl.start()
        self.port.side_effect=Stop("競合")
        with self.assertRaisesRegex(Stop,"競合"):
            self.cl.start()
        self.assertEqual(self.cl.r["admin_children"],[])
        self.assertFalse(self.cl.data.exists())

    def test_auth_isolation(self):
        self.cl.home.mkdir(mode=0o700)
        with mock.patch.dict(os.environ,{"MYSQL_HOME":"outside","MYSQL_TEST_LOGIN_FILE":"outside","MYSQL_PWD":"private"}):
            env=m.clean_env(self.cl.home)
            self.assertEqual(set(env),{"HOME","PATH","LC_ALL","TZ","MYSQL_TEST_LOGIN_FILE"})
            self.assertEqual(env["MYSQL_TEST_LOGIN_FILE"],str(self.cl.home/"unused-login"))
        for name in (".mylogin.cnf",".my.cnf","unused-login"):
            p=self.cl.home/name
            p.symlink_to(self.cl.root/"absent")
            with self.assertRaises(Stop):
                m.clean_env(self.cl.home)
            p.unlink()

    def test_start_identity_mismatch(self):
        self.sockets.return_value=["127.0.0.1:55432","[::1]:33060"]
        with self.assertRaises(Stop):
            self.cl.start()
        self.assertEqual(len(self.cl.r["admin_children"]),1)
        with self.assertRaises(Stop):
            self.cl.clean()
        self.assertTrue(self.cl.r["server"]["reaped"])
        self.assertTrue(self.cl.data.is_dir())
        self.assertFalse(live.cleanup_ok(dict(cluster=self.cl.r,groups=[])))

    def test_interrupted_initializer(self):
        self.cl.tools["mysqld"].write_text("#!"+sys.executable+"\nimport sys; sys.exit(1)\n")
        with self.assertRaises(Stop):
            self.cl.start()
        self.assertIsNone(self.cl.server)
        self.assertTrue(self.cl.r["admin_children"][0]["reaped"])
        self.cl.clean()
        self.assertFalse(self.cl.root.exists())

    def test_owned_child_and_unknown_data(self):
        self.cl.start()
        (self.cl.data/"auto.cnf").write_text("[auto]\nserver-uuid=33333333-1234-1234-1234-123456789abc\n")
        with self.assertRaises(Stop):
            self.cl.clean()
        self.assertTrue(self.cl.r["server"]["reaped"])
        self.assertTrue(self.cl.root.exists())
        self.assertFalse(live.cleanup_ok(dict(cluster=self.cl.r,groups=[])))

    def test_stop_and_reap_failure(self):
        self.cl.start()
        with mock.patch.object(self.cl.server,"wait",side_effect=subprocess.TimeoutExpired("mock",1)), \
                self.assertRaises(subprocess.TimeoutExpired):
            self.cl.clean()
        self.assertFalse(self.cl.r["server"]["reaped"])
        self.assertTrue(self.cl.root.exists())
        self.assertFalse(live.cleanup_ok(dict(cluster=self.cl.r,groups=[])))

    def test_removal_interrupt_retains_first(self):
        original=shutil.rmtree
        def interrupted(path):
            original(path)
            raise KeyboardInterrupt()
        with mock.patch.object(m.shutil,"rmtree",interrupted), self.assertRaisesRegex(Stop,"最初"):
            with live.closing(self.cl.r,self.cl.clean):
                raise Stop("最初の理由")
        self.assertFalse(self.cl.root.exists())
        self.assertEqual(self.cl.r["cleanup_failure"],"中断")
        self.assertFalse(live.cleanup_ok(dict(cluster=self.cl.r,groups=[])))

    def test_grants_and_innodb(self):
        cl=mock.Mock(uuid=UUID,markers=[])
        def sql(query):
            if "SELECT plugin" in query:
                return "caching_sha2_password"
            if "SELECT table_schema" in query:
                perms = ["DELETE","INSERT","SELECT","UPDATE"] if "t13_b01_p" in query else ["SELECT"]
                return "\n".join("t13_b01\t"+t+"\t"+p+"\tNO" for t,ps in (("items",perms),("typed",["SELECT"])) for p in ps)
            if "SELECT table_name" in query:
                return "items\tInnoDB\tutf8mb4_general_ci\ntyped\tInnoDB\tutf8mb4_general_ci"
            return "0"
        cl.sql.side_effect=sql
        p,r=fixture.target_setup(cl,"t13_b01")
        self.assertNotEqual(p["Password"],r["Password"])
        for needle in ("SELECT plugin","SELECT table_schema","mysql.role_edges","SELECT table_name"):
            cl.sql.side_effect=lambda q: "other" if needle in q else sql(q)
            with self.subTest(needle=needle),self.assertRaises(Stop):
                fixture.target_setup(cl,"t13_b01")
