"""レビューで見つかった境界を、実行順・保存結果までネットワークなしで検査する。"""
from contextlib import ExitStack, redirect_stdout
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch

import run_live as runner
import suite as s
from test_live import Peer, console

# 本物のJSを読み、targetを呼んだ場合だけ、固定製品の期限例外に相当する入力を返す。
NODE = """
const fs = require("fs"), vm = require("vm");
const data = JSON.parse(fs.readFileSync(0, "utf8"));
if (data.undefined) data.health[0].spid = undefined;
const events = [], calls = [];
const context = {nyanAllParams:data.args, console:{log:s=>events.push(s)},
 nyanRunSQL(file) {
   calls.push(file);
   if (file === "./first.sql") return {rowsAffected:1};
   if (file === "./health.sql") return data.health;
   if (file !== "./target.sql") throw Error("unexpected");
   throw {toString:()=>"error executing SQL query: context deadline exceeded"};
 }};
try {vm.runInNewContext(fs.readFileSync(process.argv[1],"utf8"), context)} catch {}
process.stdout.write(JSON.stringify({events,calls}));
"""


class HealthPeer(Peer):
    def __init__(self, health, undefined):
        super().__init__()
        self.health = health
        self.undefined = undefined
        self.calls = []

    def request_limit(self, msg, markers, timeout):
        args = msg["params"]["arguments"]
        if args.get("step") != "deadline":
            return super().request_limit(msg, markers, timeout)
        self.mutation_row["send_state"] = "送信済み"
        self.writes.append((msg["id"], "deadline"))
        node = shutil.which("node") or str(Path.home() / ".cache/codex-runtimes/codex-primary-runtime/dependencies/node/bin/node")
        data = {"args": args, "health": self.health, "undefined": self.undefined}
        raw = subprocess.check_output([node, "-e", NODE, str(s.HERE / "deadline.js")], input=json.dumps(data), text=True, timeout=5)
        reply = json.loads(raw)
        self.calls = reply["calls"]
        self.events = list(map(console, reply["events"]))
        for e in self.events:
            sec = "30" if e["message"] == "sql-deadline" else "00"
            e["time"] = "2026-12-21T09:00:" + sec + "+09:00"
        self.clock += 30
        return s.t05.ERROR


def session_cases():
    base = {"spid": 19, "depth": 1, "state": 1, "lock_wait": -1}
    for value in (19, 1, 32767, 0, -1, None, "12", "e", True, False, 0.55, 32768, 8):
        yield repr(value), [dict(base, spid=value)], False, type(value) is int and value in (19, 1, 32767)
    yield "undefined", [base], True, False
    for col in base:
        yield "missing_" + col, [{k: v for k, v in base.items() if k != col}], False, False
    for col in ("state", "depth", "lock_wait"):
        for n, val in enumerate([str(base[col]), True, 0]):
            yield f"{col}_{n}", [dict(base, **{col: val})], False, False
    for name, rows in [("empty", []), ("two", [base, base]), ("extra", [dict(base, extra=0)]),
                       ("null_row", [None]), ("wrong_collection", {"0": base, "length": 1})]:
        yield name, rows, False, False


class ReviewTests(unittest.TestCase):
    def test_health_before_target(self):
        for name, rows, undefined, valid in session_cases():
            with self.subTest(name=name):
                peer = HealthPeer(rows, undefined)
                report = {"runs": [], "observer_session": 8}
                with patch.object(s.time, "monotonic", side_effect=lambda: peer.clock):
                    if valid:
                        s.sequence(peer, peer, Path("."), [], report)
                    else:
                        with self.assertRaises(s.a.Failure):
                            s.sequence(peer, peer, Path("."), [], report)
                self.assertEqual(peer.calls, ["./first.sql", "./health.sql"] + (["./target.sql"] if valid else []))
                self.assertEqual(len(peer.writes), 16 if valid else 14)
                if valid:
                    self.assertEqual(report["runs"][13]["session"], rows[0]["spid"])
                    self.assertTrue(report["runs"][13]["health_match"])
                else:
                    self.assertEqual(peer.writes[-1][1], "deadline")
                    self.assertEqual(report["B"], "FAIL")

    def test_deadline_progress(self):
        for value in ("", "0", "-1", "01", "8", "32768", "1.5", "１２", "19/extra"):
            with self.subTest(value=value), self.assertRaises(s.a.Failure):
                s.progress([console("prior-one"), console("enter-target/" + value)], {}, 8)
        for invalid in ([console("enter-target/19")], [console("prior-one"), console("enter-target")]):
            with self.assertRaises(s.a.Failure):
                s.progress(invalid, {}, 8)

    def test_failed_release_in_saved_report(self):
        import control
        child_program = """
import sys,json
fault=sys.argv[1]
state="not_started"
def send(body): print(json.dumps(body),flush=True)
send({"ok":True,"ready":True})
for cmd in sys.stdin:
 cmd=cmd.strip()
 if cmd=="identity": send({"ok":True,"reference_match":True,"session":8})
 elif cmd=="create": send({"ok":True,"objects":{"items":11,"gate":12}})
 elif cmd=="lock": state="held"; send({"ok":True,"lock_state":state})
 elif cmd=="cleanup":
  if fault=="bare": send({"ok":True}); break
  failed=fault=="failed_cleanup"
  tables=dict.fromkeys(("items","gate"), "unverified" if failed else "dropped_absent")
  if fault=="missing_table": tables["gate"]="not_created"
  info={"lock_state":state if failed else "released","tables":tables,"connection_released":True,"pool_closed":True}
  if fault=="open_pool": info["pool_closed"]=False
  send({"ok":not failed,"cleanup":info})
  sys.exit(int(failed))
 elif cmd in ("release","settle"):
  if fault=="pipe": break
  reject=fault in ("release","settle","bare","failed_cleanup")
  state="rollback_failed" if reject else "released"
  send({"ok":False,"stage":"command","lock_state":state} if reject else {"ok":True,"lock_state":state})
"""
        for fault in ("release", "settle", "pipe", "bare", "failed_cleanup", "missing_table", "open_pool", "normal"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp, ExitStack() as stack:
                def observer(args, env, markers, report):
                    return control.Observer([sys.executable, "-I", "-u", "-c", child_program, fault, "live"], {}, markers, report)

                def product(work, env, obs, tools, private, markers, report):
                    report.update(reaped=True, objects=obs.request("create")["objects"])
                    obs.request("lock")
                    if fault in ("settle", "pipe"):
                        raise s.a.Failure("先行要求の不一致")
                    obs.request("release")
                for obj, key, value in [(s.b, "ROOT", Path(tmp)), (s, "verify", lambda: {}),
                        (s, "build", lambda work: Path(__file__)), (s, "Observer", observer),
                        (runner, "run_product", product), (runner.ssl, "SSLContext", Mock()),
                        (runner.sys.stdin, "isatty", lambda: True), (runner.sys.stderr, "isatty", lambda: True),
                        (s.b, "read_password", lambda: "private-fixture-only"),
                        (runner.platform, "system", lambda: "Darwin"), (runner.platform, "machine", lambda: "arm64")]:
                    stack.enter_context(patch.object(obj, key, value))
                stack.enter_context(redirect_stdout(io.StringIO()))
                stack.callback(os.umask, os.umask(0o077))
                self.assertEqual(runner.run("live"), 0 if fault == "normal" else 1)
                record = json.loads(next(Path(tmp).glob("t08-live-*/result.json")).read_bytes())
                self.assertTrue(record["reaped"] and record["observer_reaped"] and record["fixtures_removed"])
                commands = [e["command"] for e in record["observer_events"]]
                self.assertEqual(commands, ["startup", "identity", "create", "lock",
                                            "settle" if fault in ("settle", "pipe") else "release", "cleanup"])
                if fault == "normal":
                    self.assertEqual((record["status"], record["cleanup"]), ("completed", "確認済み"))
                    continue
                self.assertEqual((record["status"], record["cleanup"]), ("FAIL", "未確認"))
                if fault in ("settle", "pipe"):
                    self.assertEqual(record["reason"], "先行要求の不一致")
                    self.assertEqual(record["release_unconfirmed"], "settle")
                elif fault in ("release", "bare", "failed_cleanup"):
                    self.assertEqual(record["reason"], "観測器・command")
                    self.assertEqual(record["observer_lock_state"], "rollback_failed")
                    self.assertEqual(record["release_unconfirmed"], "release")
                if fault == "failed_cleanup":
                    self.assertEqual(record["observer_exit"], 1)
                    self.assertEqual(record["observer_cleanup"]["tables"], dict.fromkeys(("items", "gate"), "unverified"))
                if fault == "pipe":
                    self.assertEqual(record["observer_events"][-1]["send_state"], "未送信")
