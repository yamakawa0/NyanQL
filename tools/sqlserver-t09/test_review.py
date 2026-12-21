"""T09レビューのGit事前確認、DB由来の返却キー、観測通信の回帰。"""
import fcntl
import json
import os
import platform
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import t09
from fixtures import CHECK, HERE, a
from observation import Remote
from test_t09 import CASES, reply


class PreflightTests(unittest.TestCase):
    def test_real_git_and_failures_before_start(self):
        # テスト専用リポジトリの参照だけを操作する。リモート通信は行わない。
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "repo"
            records = Path(tmp) / "records"
            root.mkdir()
            records.mkdir()
            real_git = shutil.which("git")
            def git(*args):
                return subprocess.check_output([real_git, "-c", "core.hooksPath=/dev/null", "-C", root, *args],
                                               text=True, stderr=subprocess.DEVNULL).strip()
            git("init", "-q")
            git("symbolic-ref", "HEAD", "refs/heads/feature/sqlserver")
            git("-c", "user.name=T09", "-c", "user.email=t09@example.invalid", "-c", "commit.gpgSign=false",
                "commit", "-q", "--allow-empty", "-m", "合成試験")
            head = git("rev-parse", "HEAD")
            git("remote", "add", "origin", ".")
            upstream = "refs/remotes/origin/feature/sqlserver"
            git("update-ref", upstream, head)
            git("branch", "--set-upstream-to=origin/feature/sqlserver")
            wrapper = Path(tmp) / "git"
            log = Path(tmp) / "argv"
            wrapper.write_text("""#!/bin/sh
printf '%s\\n' "$*" >> "$T09_ARGV"
if [ "$*" = 'branch --show-current' ]; then exit 129; fi
"$T09_REAL_GIT" "$@" || exit $?
if [ "$*" = "$T09_FAIL_COMMAND" ]; then exit 7; fi
""")
            wrapper.chmod(0o700)
            commands = ["rev-parse --abbrev-ref HEAD", "rev-parse HEAD", "rev-parse --abbrev-ref @{u}",
                        "rev-parse @{u}", "status --porcelain"]
            env = dict(PATH=tmp + os.pathsep + os.environ["PATH"], T09_REAL_GIT=real_git,
                       T09_ARGV=str(log), T09_FAIL_COMMAND="")
            with patch.dict(os.environ, env), patch.object(t09, "ROOT", root), patch.object(t09.b, "ROOT", records), \
                    patch.object(t09.platform, "system", return_value="Darwin"), \
                    patch.object(t09.platform, "machine", return_value="arm64"), \
                    patch.object(t09, "execute") as start:
                t09.git_check(head)
                self.assertEqual(log.read_text().splitlines(), commands)

                def stop(reason, reviewed=head):
                    with self.assertRaisesRegex(a.Failure, reason):
                        t09.run(["live", reviewed])
                    start.assert_not_called()
                    self.assertEqual(list(records.glob("t09-live-*")), [])

                for i, cmd in enumerate(commands):
                    log.write_text("")
                    with patch.dict(os.environ, T09_FAIL_COMMAND=cmd):
                        stop("取得失敗")
                    self.assertEqual(log.read_text().splitlines(), commands[:i+1])
                stop("受理コミット", "x" * 40)
                stop("HEADの不一致", "1" * 40)
                git("checkout", "-q", "--detach", head)
                stop("ブランチの不一致")
                git("checkout", "-q", "-b", "other")
                stop("ブランチの不一致")
                git("checkout", "-q", "feature/sqlserver")
                git("branch", "--unset-upstream")
                stop("追跡先名の取得失敗")
                git("update-ref", "refs/remotes/origin/other", head)
                git("branch", "--set-upstream-to=origin/other")
                stop("追跡先名の不一致")
                git("branch", "--set-upstream-to=origin/feature/sqlserver")
                git("-c", "user.name=T09", "-c", "user.email=t09@example.invalid", "-c", "commit.gpgSign=false",
                    "commit", "-q", "--allow-empty", "-m", "追跡先との差")
                head = git("rev-parse", "HEAD")
                stop("追跡先コミットの不一致", head)
                git("update-ref", upstream, head)
                (root / "untracked").touch()
                stop("作業ツリーの不一致", head)
                (root / "untracked").unlink()
                with (records / ".t09.lock").open("a") as lock:
                    fcntl.flock(lock, fcntl.LOCK_EX)
                    stop("排他ロック", head)
                with patch.object(t09, "verify", side_effect=a.Failure("T09資材一覧")):
                    stop("T09資材一覧", head)
                old = records / "t09-live-existing"
                old.mkdir()
                with self.assertRaisesRegex(a.Failure, "既存のT09"):
                    t09.run(["live", head])
                self.assertEqual(list(records.glob("t09-live-*")), [old])
                start.assert_not_called()


class ReadTests(unittest.TestCase):
    def test_typed_key_in_both_representations(self):
        c = CASES[5]
        values = {"id": c["stored_id"], "amount": c["stored_amount"]}
        def body(row):
            return {"rows": [row], "js_strings": True}
        good = body(dict(values, case_key=106))
        t09.check_reply(reply(good), "a", "read", c, 106, [])
        t09.check_reply(reply(body(values)), "a", "example", c, 106, [])
        for row in [values, dict(values, case_key=106, extra=1),
                    *(dict(values, case_key=k) for k in (105, -106, True, "106", 106.0, 106.5, None))]:
            bad = body(row)
            for text, structured in [(bad, good), (good, bad), (bad, bad)]:
                with self.subTest(row=row), self.assertRaises(a.Failure):
                    frame = reply(text)
                    frame["structuredContent"] = structured
                    t09.check_reply(frame, "a", "read", c, 106, [])

    def test_bundled_validation_and_db_key_in_js(self):
        script = """
        const fs = require("fs"), vm = require("vm");
        const cases = JSON.parse(fs.readFileSync(process.argv[1], "utf8"));
        const check = new vm.Script(fs.readFileSync(process.argv[2], "utf8"));
        for (const c of cases) {
          const r = check.runInNewContext({nyanAllParams: {id:c.id, amount:c.amount}});
          if (r.success !== ("stored_id" in c)) process.exit(1);
        }
        """ + (HERE / "route.js").read_text() + """
        let row;
        const nyanRunSQL = () => [row];
        const nyanCallMe = () => ({success:true,status:200,result:[row]});
        for (const route of ["a","b"]) {
          row = {id:"0",amount:"0.000000000000000000",case_key:105};
          if (preciseOperation(route,"read",{case_key:106}).rows[0].case_key !== 105) process.exit(2);
          for (const value of [null, true, "106", 106.5, undefined]) {
            row.case_key = value;
            try { preciseOperation(route,"read",{case_key:106}); } catch (err) { continue; }
            process.exit(3);
          }
        }
        """
        subprocess.run(["node", "-e", script, HERE / "cases.json", CHECK], check=True, timeout=10)

    @unittest.skipUnless(platform.system() == "Darwin" and platform.machine() == "arm64" and
                         (t09.b.ROOT / a.BINARY).is_file(), "固定Mac候補の検索SQL異常対照")
    def test_first_wrong_sqlite_read_stops_the_product_workload(self):
        original = t09.write_queries
        send = t09.t05.Session.send
        for condition, wrong_key, index, route, key, prior in [
            ("k=106", "105", 18, "a", 106, 6),
            ("k=206", "205", 108, "b", 206, 18),
            ("k>=201", "k-100", 93, "b", 201, 13),
            ("k=210 AND (SELECT COUNT(*) FROM [{table}])=24", "110", 128, "b", 210, 24),
            ("k=107", "105", 21, "a", 107, 7),
        ]:
            sent = []
            def record(session, msg):
                if msg["method"] == "tools/call":
                    name = msg["params"]["name"]
                    sent.append((name, msg["params"]["arguments"].get("case_key")))
                return send(session, msg)

            def redirect(work, token, live, owner):
                original(work, token, live, owner)
                file = work / "read.sql"
                cond = condition.format(table="nyanql_t09_" + token)
                source = file.read_text()
                self.assertEqual(source.count("=/*case_key*/0"), 1)
                file.write_text(source.replace("=/*case_key*/0",
                                f"=(SELECT CASE WHEN {cond} THEN {wrong_key} ELSE k END FROM (SELECT /*case_key*/0 AS k))"))

            with self.subTest(condition=condition), tempfile.TemporaryDirectory() as tmp, \
                    patch.object(t09, "write_queries", redirect), patch.object(t09.t05.Session, "send", record):
                dest = Path(tmp) / "result.json"
                self.assertEqual(t09.execute(False, None, dest), 1)
                r = json.loads(dest.read_text())
                self.assertEqual((len(sent), len(r["runs"]), sent[-1]), (index, index, (route+"_read", key)))
                writes = [pair for pair in sent if pair[0].endswith("_save")]
                self.assertEqual(len(set(writes)), len(writes))
                self.assertEqual(r["reason"], "再取得行のキー")
                self.assertEqual(r["runs"][-1]["first_failure"], r["reason"])
                self.assertTrue(r["runs"][-1]["response_received"] and r["diagnostic_matches_prior"])
                self.assertEqual(r["diagnostic_count"], prior)
                self.assertTrue(r["reaped"] and r["fixtures_removed"])
                self.assertEqual(r["cleanup"], "確認済み")


class ProtocolTests(unittest.TestCase):
    def test_child_pipe_rejection_and_lost_sync(self):
        # 別プロセスから有効な拒否、改行前のEOF、秘密値を含む応答を返す。
        peer = """
import json, os, sys
from pathlib import Path
trace = Path(sys.argv[2])
print('{"ok":true,"ready":true}', flush=True)
for line in sys.stdin:
    command = line.rstrip("\\n")
    with trace.open("a") as f: print(command, file=f)
    if command == "cleanup":
        print('{"ok":true,"absent":true,"connection_released":true,"pool_closed":true}', flush=True)
        sys.exit(0)
    if sys.argv[1] == "reject":
        print('{"ok":false}', flush=True)
    elif sys.argv[1] == "private":
        print(json.dumps({"ok":False,"detail":"T09-synthetic-private"}), flush=True)
    else:
        os.write(1, b'{"ok":false}')
        os.close(1)
sys.exit(1)
"""
        for mode, cause in [("reject", "観測器・rows"), ("partial", "応答EOF"), ("private", "privacy")]:
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as tmp:
                log = Path(tmp) / "commands"
                report = {"observer_events": [], "object_id": 51}
                remote = Remote([sys.executable, "-c", peer, mode, str(log)], {}, ["T09-synthetic-private"], report)
                try:
                    remote.request("startup")
                    with self.assertRaisesRegex(a.Failure, cause):
                        remote.request("rows")
                    self.assertEqual(remote.sync, mode == "reject")
                finally:
                    if mode == "reject":
                        remote.close()
                    else:
                        with self.assertRaisesRegex(a.Failure, "観測器同期不明"):
                            remote.close()
                self.assertEqual(log.read_text().splitlines(), ["rows", "cleanup"] if mode == "reject" else ["rows"])
                self.assertTrue(report["observer_reaped"])
                self.assertEqual(report["observer_exit"], 0 if mode == "reject" else 1)
                self.assertEqual(report["observer_events"][1]["reason"], cause)
                self.assertEqual("observer_cleanup" in report, mode == "reject")
                self.assertNotIn("T09-synthetic-private", json.dumps(report))


class LauncherTests(unittest.TestCase):
    @unittest.skipUnless(Path("/bin/zsh").is_file(), "Mac手順のZshが必要")
    def test_bash_and_zsh_launch_order(self):
        # 子シェルだけに合成ホームを渡し、絶対パスで起動されるPythonもテスト用の記録器にする。
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            ca = root / ".config/nyanql-probe/ca.pem"
            ca.parent.mkdir(parents=True)
            ca.write_text("synthetic fixture")
            py = root / ".cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3"
            py.parent.mkdir(parents=True)
            def stub(path, body):
                path.write_text("#!/bin/sh\nset -eu\n" + body + "\n")
                path.chmod(0o700)
            stub(py, """
test "$PWD" = "$T09_REPOSITORY"
test "$#" -eq 4 && test "$1" = "-EsB" && test "$2" = "tools/sqlserver-t09/t09.py" && test "$4" = "$T09_COMMIT"
echo "$3" >> "$T09_CALLS"
if [ "$3" = preflight ] && [ "$T09_FAULT" = git ]; then echo '事前確認停止 Git・HEADの取得失敗' >&2; exit 1; fi
""")
            stub(root / "uname", "echo 'Darwin arm64'")
            stub(root / "lsof", """test "$T09_FAULT" != listener
printf 'cssh\\nn127.0.0.1:11433\\n'""")
            stub(root / "go", """case "$1" in
version) echo 'go version go1.27.4 darwin/arm64';;
list) echo 'github.com/microsoft/go-mssqldb v1.12.0';;
*) exit 1;;
esac""")
            calls = root / "calls"
            commit = "1" * 40
            for shell in ("/bin/bash", "/bin/zsh"):
                for fault, stages, reason in [("", ["preflight", "live"], ""),
                                              ("git", ["preflight"], "Git・HEADの取得失敗"),
                                              ("listener", ["preflight"], "専用待受の照合失敗")]:
                    calls.write_text("")
                    env = dict(HOME=tmp, PATH=tmp + ":/usr/bin:/bin", T09_REPOSITORY=str(t09.ROOT),
                               T09_COMMIT=commit, T09_CALLS=str(calls), T09_FAULT=fault)
                    p = subprocess.run([shell, HERE / "run_mac.sh", commit], cwd=tmp, env=env, text=True,
                                       stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=20)
                    with self.subTest(shell=shell, fault=fault):
                        self.assertEqual(p.returncode, int(bool(fault)), p.stdout)
                        self.assertIn("T09_exit=" + str(p.returncode), p.stdout)
                        self.assertIn(reason, p.stdout)
                        self.assertEqual(calls.read_text().splitlines(), stages)
