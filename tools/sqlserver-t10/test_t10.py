"""T10の固定期待値、通信境界、異常後の停止・回収。すべてローカルで実施する。"""
import copy
import fcntl
import json
import os
import platform
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import t10
from t10data import CASES, COLUMNS, HERE, a, b, expected, fingerprint, known_row, queries
from t10observer import Remote, read_reply


def frame(text, structured):
    return {"content": [{"type": "text", "text": json.dumps(text, ensure_ascii=False)}], "structuredContent": structured}


def body(value, key):
    kind = {str: "string", bool: "boolean", int: "number", type(None): "null"}[type(value)]
    return {"row": {"case_key": key, "cell": value}, "js_type": kind}


class Contract(unittest.TestCase):
    def test_scalar_mutations(self):
        changes = {1: ["山田😀", "山田�😀", "å±±"], 2: ["O'Reilly"], 3: ["前後"], 4: [None], 6: [""],
                   8: ["ab", "ab  "], 9: ["山"], 10: [{"a": 1}], 11: [[1]], 12: [None], 13: [True],
                   14: [False], 19: [False], 20: [True], 21: [0], 22: [0], 23: [1], 24: [False],
                   25: ["2026-11-30T00:00:00"], 27: ["03:04:05.12"], 28: ["03:04:05.1234570"],
                   29: ["03:04:05.123456"], 30: ["2026-01-02T03:04:30"], 31: ["2026-01-02T03:04:05.005"],
                   35: ["2026-01-02T03:04:05.123456"], 36: ["2026-01-01T18:19:05+00:00"],
                   37: ["2026-01-02T23:04:05.120+03:30"], 38: ["2026-01-02T03:04:05.1234500Z"],
                   39: ["2026-11-30T06:55:00.1234567+00:00"]}
        for i, c in enumerate(CASES, 1):
            value = expected(c, True)
            good = body(value, 100 + i)
            t10.check_reply(frame(good, good), "a", "read", 100 + i, value, [])
            bad = []
            for wrong in changes.get(i, []):
                item = copy.deepcopy(good)
                item["row"]["cell"] = wrong
                bad.append(item)
            if i in (15, 16, 17, 18):
                self.assertEqual(len(value), (4000, 4001, 8000, 8001)[i-15])
                if i == 16:
                    self.assertEqual(len(value.encode()), 12003)
                for wrong in (value[:len(value)//2], value[1:], "X"+value[1:],
                              value[:len(value)//2]+"X"+value[len(value)//2+1:], value[:-1]+"X",
                              value[len(value)//2:]+value[:len(value)//2]):
                    item = copy.deepcopy(good)
                    item["row"]["cell"] = wrong
                    bad.append(item)
            for missing in ("case_key", "cell"):
                item = copy.deepcopy(good)
                del item["row"][missing]
                bad.append(item)
            item = copy.deepcopy(good)
            item["row"]["case_key"] += 100
            bad.append(item)
            for item in bad:
                for text, structured in [(item,good), (good,item), (item,item)]:
                    with self.subTest(case=c["id"]), self.assertRaises(a.Failure):
                        t10.check_reply(frame(text,structured), "a", "read", 100+i, value, [])

    def test_js_types_before_json_serialization(self):
        js = (HERE / "route.js").read_text() + """
        let row;
        const nyanRunSQL = () => [row];
        const nyanCallMe = () => ({success:true, status:200, result:[row]});
        for (const route of ["a","b"]) {
            for (const [col,kind,cell,ok] of [
                ["z7","string","2026-11-30T15:55:00.1234567+09:00",true],
                ["z7","string",new Date("2026-11-30T06:55:00Z"),false],
                ["nv","string",'{"a":1}',true],["nv","string",{a:1},false],
                ["nv","string",[1],false],["b","boolean",0,false],["n","number",true,false],
                ["b","boolean",false,true],["n","number",0,true],["d","string",null,true]
            ]) {
                row={case_key:101,cell};
                let accepted=false;
                try { const got=runCase(route,"read",{case_key:101,column:col},{[col]:kind});
                      accepted=got.row===row && got.js_type===(cell===null?"null":kind); }
                catch (err) {}
                if (accepted!==ok) process.exit(1);
            }
        }
        """
        subprocess.run(["node","-e",js],check=True,timeout=12)

    def test_observation_order_types_and_full_content(self):
        rows = [known_row(101+i, c, True) for i, c in enumerate(CASES)]
        count, digest = fingerprint(rows)
        self.assertEqual((count,digest), (43,"5e93619a56537006912babafd717575e1fbac8e8ce0b53728ae604880958dc27"))
        both = rows + [known_row(201+i, c, True) for i, c in enumerate(CASES)]
        self.assertEqual(fingerprint(both), (86, "fa8ed880e794bcd3b386a81cd1923ecb2890984a1fbaa8194061ba90f59da641"))
        for changed in [rows[:-1], rows[1:]+rows[:1], [rows[1]]+rows[1:]]:
            self.assertNotEqual(fingerprint(changed), (count,digest))
        for i in (14,15,16,17):
            j = 1 + sorted(COLUMNS).index(CASES[i]["column"])
            value = rows[i][j]
            for at in (0,len(value)//2,len(value)-1):
                changed = copy.deepcopy(rows)
                changed[i][j] = value[:at] + "X" + value[at+1:]
                self.assertNotEqual(fingerprint(changed), (count,digest))
        self.assertNotEqual(fingerprint([[1,None]]), fingerprint([[1,""]]))

    def test_privacy_and_mcp_embedded_limits(self):
        secret = "T10-synthetic-marker"
        good = body("山", 101)
        for value in [secret, json.dumps({"nested":secret},ensure_ascii=True)]:
            bad = body(value,101)
            with self.assertRaisesRegex(a.Failure, "privacy"):
                t10.check_reply(frame(bad,good), "b", "read",101,"山",[secret])
        large = body("山"*24000,101)
        with self.assertRaisesRegex(a.Failure, "size limit"):
            t10.check_reply(frame(large,large),"a","read",101,large["row"]["cell"],[])

    def test_observer_pipe_boundaries(self):
        for raw, label in [(b'{"ok":true}',"EOF"), (b'x'*8193,"構造"), (b"{}\n{}\n","構造")]:
            with tempfile.TemporaryFile() as f:
                f.write(raw)
                f.seek(0)
                with self.assertRaisesRegex(a.Failure,label):
                    read_reply(f,0.1)
        rd,wr = os.pipe()
        with os.fdopen(rd,"rb") as reader, os.fdopen(wr,"wb") as writer:
            writer.write(b'{"ok"')
            writer.flush()
            with self.assertRaisesRegex(a.Failure,"期限"):
                read_reply(reader,0.02)

    def test_remote_reaps_and_skips_cleanup_after_sync_loss(self):
        peer = """import json,sys
from pathlib import Path
print('{"ok":true,"ready":true}',flush=True)
for line in sys.stdin:
    with Path(sys.argv[1]).open("a") as f: f.write(line)
    if line=="cleanup\\n":
        print('{"ok":true,"absent":true,"connection_released":true,"pool_closed":true}',flush=True)
        sys.exit(0)
    print(sys.argv[2],flush=True)
sys.exit(1)
"""
        good = dict(ok=True, spid=66, count=1, digest="a"*64)
        for data, sync, reason in [({"ok":False},True,"観測器・rows"),(dict(good,spid=65),False,"形式"),
                                   (dict(good,count=True),False,"形式"),(dict(good,digest="x"),False,"形式"),
                                   (dict(good,unknown="T10-private-test"),False,"privacy")]:
            with self.subTest(reason=reason), tempfile.TemporaryDirectory() as tmp:
                trace = Path(tmp)/"commands"
                report = dict(observer_events=[], observer_session=66, object_id=51)
                obs = Remote([sys.executable,"-c",peer,str(trace),json.dumps(data)],{},["T10-private-test"],report)
                try:
                    obs.request("startup")
                    with self.assertRaisesRegex(a.Failure,reason):
                        obs.rows()
                    self.assertEqual(obs.sync,sync)
                finally:
                    if sync:
                        obs.close()
                    else:
                        with self.assertRaisesRegex(a.Failure,"同期不明"):
                            obs.close()
                self.assertEqual(trace.read_text().splitlines(),["rows","cleanup"] if sync else ["rows"])
                self.assertTrue(report["observer_reaped"])
                self.assertEqual(report["observer_exit"], 0 if sync else 1)
                self.assertNotIn("T10-private-test",json.dumps(report))

    def test_sql_templates(self):
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            queries(work, "a"*32, True, 51)
            for col, decl in COLUMNS.items():
                sel=(work/f"read_{col}.sql").read_text()
                ins=(work/f"save_{col}.sql").read_text()
                self.assertIn(f"[{col}] AS cell",sel)
                self.assertNotIn("CAST",sel)
                self.assertIn(f"CAST(/*value*/'x' AS {decl})",ins)
                self.assertTrue(all("/*case_key*/0" in sql and "OBJECT_ID(" in sql and "= 51;" in sql for sql in (ins,sel)))

    def test_history_lock_and_git_stop_before_execution(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(b,"ROOT",Path(tmp)), \
                patch.object(t10.platform,"system",return_value="Darwin"), patch.object(t10.platform,"machine",return_value="arm64"), \
                patch.object(t10.t09,"git_check") as git, patch.object(t10,"execute") as execute, patch.object(t10,"verify"):
            commit="1"*40
            git.side_effect=a.Failure("Git失敗")
            with self.assertRaisesRegex(a.Failure,"Git失敗"): t10.run(["live",commit])
            git.side_effect=None
            with (Path(tmp)/".t10.lock").open("a") as lock:
                fcntl.flock(lock,fcntl.LOCK_EX)
                with self.assertRaisesRegex(a.Failure,"排他"): t10.run(["live",commit])
            self.assertEqual(list(Path(tmp).glob("t10-live-*")),[])
            (Path(tmp)/"t10-live-existing").mkdir()
            with self.assertRaisesRegex(a.Failure,"既存"): t10.run(["live",commit])
            execute.assert_not_called()


@unittest.skipUnless(platform.system()=="Darwin" and platform.machine()=="arm64" and (b.ROOT/a.BINARY).is_file(),
                     "Mac固定候補の異常対照")
class Candidate(unittest.TestCase):
    def test_wrong_equal_row_and_no_retry(self):
        def redirected(work, token, live, owner):
            queries(work, token, live, owner)
            p=work/"read_nv.sql"
            p.write_text(p.read_text().replace("=/*case_key*/0","=(SELECT CASE WHEN k=201 THEN 101 ELSE k END FROM (SELECT /*case_key*/0 AS k))"))
        sent=[]
        send=t10.Session.send
        def count(session,message,deadline):
            if message["method"]=="tools/call":
                sent.append((message["params"]["name"],message["params"]["arguments"]["case_key"]))
            return send(session,message,deadline)
        with tempfile.TemporaryDirectory() as d, patch.object(t10,"queries",redirected), patch.object(t10.Session,"send",count):
            dest=Path(d)/"result.json"
            self.assertEqual(t10.execute(False,None,dest),1)
            r=json.loads(dest.read_bytes())
        self.assertEqual((len(sent),sent[-1],len(set(sent))), (88,("b_read",201),88))
        self.assertEqual((r["diagnostic_count"],r["diagnostic_matches_prior"],r["cleanup"]), (44,True,"確認済み"))
        self.assertTrue(r["reaped"] and r["fixtures_removed"])
        self.assertEqual(r["reason"],"返却行・型・値")

    def test_missing_long_tail(self):
        def truncate(work, token, live, owner):
            queries(work, token, live, owner)
            p = work / "read_nm.sql"
            p.write_text(p.read_text().replace("[nm] AS cell",
                "CASE WHEN case_key=116 THEN substr([nm],1,length([nm])-1) ELSE [nm] END AS cell"))
        with tempfile.TemporaryDirectory() as tmp, patch.object(t10, "queries", truncate):
            dest = Path(tmp) / "result.json"
            self.assertEqual(t10.execute(False, None, dest), 1)
            r = json.loads(dest.read_bytes())
        self.assertEqual(len(r["runs"]), 32)
        self.assertEqual((r["runs"][-1]["tool"], r["runs"][-1]["key"], r["reason"]), ("a_read", 116, "返却行・型・値"))
        self.assertEqual((r["diagnostic_count"], r["diagnostic_matches_prior"], r["cleanup"]), (16, True, "確認済み"))
        self.assertTrue(r["reaped"] and r["fixtures_removed"])

    def test_first_cause_on_storage_and_cleanup_failure(self):
        original=t10.Local.close
        def close(obs):
            original(obs)
            raise a.Failure("後始末異常対照")
        reads=[fingerprint([]),(1,"0"*64),fingerprint([known_row(101,CASES[0],False)])]
        with tempfile.TemporaryDirectory() as d, patch.object(t10.Local,"rows",side_effect=reads), patch.object(t10.Local,"close",close):
            dest=Path(d)/"result.json"
            self.assertEqual(t10.execute(False,None,dest),1)
            r=json.loads(dest.read_bytes())
        self.assertEqual(len(r["runs"]),1)
        self.assertEqual(r["runs"][0]["send_state"],"送信済み")
        self.assertTrue(r["runs"][0]["response_received"] and r["diagnostic_matches_attempt"])
        self.assertEqual((r["reason"],r["cleanup_failure"],r["cleanup"]),("独立接続の保存値","後始末異常対照","未確認"))
        self.assertTrue(r["reaped"] and r["fixtures_removed"])


@unittest.skipUnless(Path("/bin/zsh").is_file(), "Zshが必要")
class Launcher(unittest.TestCase):
    def test_stops_and_exit_display(self):
        # 隔離したホーム・擬似コマンドのみを使い、実行段階は呼出しを数えて返す。
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            py = root / ".cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3"
            ca = root / ".config/nyanql-probe/ca.pem"
            py.parent.mkdir(parents=True)
            ca.parent.mkdir(parents=True)
            ca.write_text("synthetic fixture")
            def stub(path, source):
                path.write_text("#!/bin/sh\nset -eu\n" + source + "\n")
                path.chmod(0o700)
            stub(py, """test "$2" = tools/sqlserver-t10/t10.py
test "$PWD" = "$T10_REPO"
echo "$3" >> "$T10_CALLS"
test "$T10_FAULT" != "$3" """)
            stub(root/"uname", "echo 'Darwin arm64'")
            stub(root/"lsof", """test "$T10_FAULT" != listener
printf 'cssh\\nn127.0.0.1:11433\\n'""")
            stub(root/"go", """case "$1" in
version) echo 'go version go1.27.4 darwin/arm64';;
list) echo 'github.com/microsoft/go-mssqldb v1.12.0';;
*) exit 1;;
esac""")
            calls = root/"calls"
            for shell in ("/bin/bash", "/bin/zsh"):
                for fault, args, stages in [("", ["1"*40], ["preflight","live"]), ("preflight", ["1"*40], ["preflight"]),
                                             ("listener", ["1"*40], ["preflight"]), ("live", ["1"*40], ["preflight","live"]),
                                             ("args", ["bad"], [])]:
                    calls.write_text("")
                    env = dict(HOME=tmp, PATH=tmp+":/usr/bin:/bin", T10_CALLS=str(calls), T10_FAULT=fault, T10_REPO=str(HERE.parents[1]))
                    res = subprocess.run([shell,HERE/"run_mac.sh",*args], cwd=root,env=env,text=True,
                                         stdout=subprocess.PIPE,stderr=subprocess.STDOUT,timeout=15)
                    with self.subTest(shell=shell,fault=fault):
                        self.assertEqual(res.returncode,int(bool(fault)))
                        self.assertIn("T10_exit="+str(res.returncode),res.stdout)
                        self.assertEqual(calls.read_text().splitlines(),stages)
