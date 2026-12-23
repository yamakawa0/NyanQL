"""T13-C-2。ChatGPTレビュー受理後、専用8.3.0で両配布本体を比較する。"""
import argparse
from collections import Counter
import dataclasses
import fcntl
import hashlib
import json
import os
from pathlib import Path
import pwd
import re
import secrets
import selectors
import shutil
import stat
import subprocess
import sys
import time

from common import HERE, C1, SQL_MODE, a, accepted, c1, env, groups, need, public, reason, spawn, Stop
from fixture_mysql import DUP, MyObserver, native_types, product_files, product_id, target_setup
from instance import Instance, memory_available, resources, toolset

closing, safe_snapshot = accepted.closing, accepted.safe_snapshot
call, difference, VERSIONS = accepted.call, accepted.difference, accepted.VERSIONS
FIRST_MATERIALS = "19ab056ada98bc849ffdcfbeb6eb191f029118dc"
FIRST_DIRECTORY = "t13-c-live-8qtirpb1"
FIRST_SHA256 = "555dd87453002b35d7ad28927f44bd1deb582f7463ab162ca63961e1e735dec8"
START = "399aae968ec4fc94cd8a6c2bec061ad209687f1c"


class ProductSession(a.Session):
    """受理済みの受信・ログ検査を使い、改行まで何バイト送ったかを要求単位で記録する。"""
    def send(self, message, deadline):
        frame = memoryview(json.dumps(message).encode() + b"\n")
        step = self.mutation_row
        stream = self.child.stdin
        offset = 0
        while offset < len(frame):
            self.quiet(deadline)
            self.reject_unassigned(self.events)
            need(not any(e["msg"] == "script_console" for e in self.events), "原因ログの先行受信")
            self.remaining(deadline)
            if step is not None:
                step.update(frame_bytes=len(frame), sent_bytes=offset, send_state="不明")
            try:
                n = os.write(stream.fileno(), frame[offset:offset + 4096])
            except (BlockingIOError, BrokenPipeError) as exc:
                if step is not None:
                    step["send_state"] = "部分送信" if offset else "未送信"
                if isinstance(exc, BrokenPipeError):
                    raise Stop("製品stdin切断") from None
                self.io.register(stream, selectors.EVENT_WRITE)
                try:
                    self.pump(deadline)
                finally:
                    self.io.unregister(stream)
                continue
            need(n > 0, "製品要求送信不明")
            offset += n
            if step is not None:
                step.update(sent_bytes=offset, send_state="送信済み" if offset == len(frame) else "部分送信")


def response_diagnosis(reply):
    flag = reply.get("isError")
    if type(flag) is bool:
        kind = "true" if flag else "false"
    else:
        kind = "欠落" if "isError" not in reply else "型不一致"
    body = reply.get("structuredContent")
    if "structuredContent" not in reply:
        shape = "欠落"
    elif body is None:
        shape = "null"
    else:
        shape = "オブジェクト" if isinstance(body, dict) else "型不一致"
    return dict(is_error=kind, fixed_mcp_error=flag is True and reply == a.t12.t11.t05.ERROR,
                structured_content=shape, sql_error_number="未確認", sql_error_cause="未確認")


def drive(io, session, section, version, target, observer, current_pid, check_budget):
    markers = io.markers
    a.same(io.request(a.a.INIT, markers, 20), {"protocolVersion":"2025-11-25",
           "capabilities":{"tools":{"listChanged":False}}, "serverInfo":{"name":"t13","version":version}}, "MCP初期化")
    io.send(a.b.request("notifications/initialized"), time.monotonic()+20)
    a.same(io.request(a.b.request("tools/list", 2), markers, 20),
           {"tools":[{"name":"entry","title":"entry","description":"","inputSchema":a.SCHEMA}]}, "ツール一覧")
    logs = io.logs()
    need(any(e["msg"] == "starting" and e.get("binary_version") == version and e.get("go_version") == "go1.27.4"
             for e in logs), "起動版")
    session["initialized"] = True
    observer.call("identity")
    pid = current_pid()
    need(type(pid) is int and pid > 0 and type(observer.pid) is int and observer.pid > 0
         and pid != observer.pid, "専用バックエンドの識別")
    session.update(product_backend=pid, observer_backend=observer.pid, gate_match=False)
    gate = dict(id=3, send_state="未送信", received=False)
    session["gate"] = gate
    io.mutation_row = gate
    ticket = "gate_" + secrets.token_hex(12)
    observer.idle()
    reply = io.request(call(3,"gate","direct",{"pid":pid,"observer":observer.pid,"ticket":ticket}),markers,20)
    gate["received"] = True
    a.same(a.t12.t11.t05.output.tool_body(reply), {"value":[{"ok":1}]}, "同一製品・接続先照合")
    need(not any(e["msg"] in ("sql_mutation_completed","script_console") for e in io.logs()), "接続照合の副作用")
    need(gate["send_state"] == "送信済み" and current_pid(ticket) == pid, "管理側の接続照合識別値・製品PID")
    session["gate_match"] = True
    io.mutation_row = None
    checked = []
    for number, case in enumerate(section,4):
        check_budget()
        if case.op == "engine":
            case = dataclasses.replace(case, want=public(case.route, [dict(db=target["DB"], engine="8.3.0", session_id=pid)]))
        step = dict(id=number, case=case.id, route=case.route, send_state="未送信", received=False)
        session["cases"].append(step)
        io.mutation_row = step
        observer.idle()
        before = io.stdout_size
        try:
            reply = io.request(call(number,case.op,case.route,case.args,case.error=="input"),markers,20)
        finally:
            step["stdout_observed"] = io.stdout_size > before
        step["received"] = True
        need(step["send_state"] == "送信済み", "応答時の送信状態")
        events = io.logs()
        try:
            facts = a.verdict(case,reply,events,session["_work"])
        except a.a.Failure:
            step["mismatch"] = difference({"value":case.want}, reply.get("structuredContent"))
            step["error_flag"] = reply.get("isError") is True
            step["response_diagnosis"] = response_diagnosis(reply)
            step["update_events"] = sum(e.get("msg")=="sql_mutation_completed" for e in events)
            step["progress_match"] = [e.get("message") for e in events if e.get("msg")=="script_console"] == case.markers
            raise
        io.mutation_row = None
        step["observed"] = facts
        rows = observer.call("rows")
        step["committed"] = safe_snapshot(rows,section)
        a.same(rows,c1.plan.rows(case.state),"要求後の全確定行")
        step["match"] = True
        # 動的項目はすでに上で全項目を個別照合。版間比較にはその判定を含める。
        normalized = dict(facts, body="接続先一致") if case.op == "engine" else facts
        checked.append([case.id,case.route,normalized,rows])
    io.finish()
    return checked


def run_session(cluster, binary, version, target, obs, section, work, record):
    need(product_id(cluster,target) is None, "起動前の製品接続")
    record.update(cases=[], initialized=False, version=version, started=a.a.now(), eof=False, forced=False)
    with selectors.DefaultSelector() as sel, spawn(record,
            [binary,"--config",work/"config.json","--api",work/"api.json","--mcp-server","t13"],
            cwd=work, env=env(cluster.home), stdin=subprocess.PIPE,stdout=subprocess.PIPE,stderr=subprocess.PIPE) as child:
        record["pid"] = child.pid
        def reap():
            if child.poll() is None:
                child.kill()
                record["forced"] = True
            record.update(exit=child.wait(timeout=8),reaped=True)
        try:
            with closing(record,reap):
                record["_work"] = work
                io = ProductSession(child,sel,cluster.markers)
                facts = drive(io,record,section,version,target,obs,lambda ticket=None:product_id(cluster,target,child.pid,ticket),cluster.check)
                record["eof"] = True
                return facts
        except BaseException as exc:
            record["first_failure"] = reason(exc)
            record["diagnostic"] = "未実施（送受信・回収・観測接続の前提不足）"
            if (record["cases"] and record["cases"][-1]["received"] and record.get("reaped")
                    and obs.synced and reason(exc) != "privacy"):
                try:
                    cluster.owner()
                    record["diagnostic"] = safe_snapshot(obs.call("rows"),section)
                except BaseException as diagnosis:
                    record["diagnostic_failure"] = reason(diagnosis)
            raise
        finally:
            record.pop("_work",None)
            record["ended"] = a.a.now()


def group_run(cluster, helper, binary, version, name, sections, db, record):
    record["phase"] = "専用DB・アカウント・権限"
    product, reader = target_setup(cluster, db)
    record.update(db=db, roles=[product["Role"],reader["Role"]], auth_plugin="caching_sha2_password", engine="InnoDB", collation="utf8mb4_general_ci", sql_mode=SQL_MODE, time_zone="+00:00")
    work = cluster.root / db
    work.mkdir(mode=0o700)
    product_files(cluster,work,product,name)
    record["phase"] = "観測接続・初期状態"
    obs = MyObserver(helper,cluster,reader,record["observer"])
    with closing(record["observer"],obs.close):
        a.same(obs.call("rows"),c1.plan.rows(c1.plan.SEED),"初期2行")
        if name == "read-child":
            record["phase"] = "独立ドライバ型・主キー違反"
            types = obs.call("types")
            record["native_difference"] = difference(native_types(),types)
            a.same(types,native_types(),"固定MySQLドライバの型・保存値")
            record["native_types"] = types
            probe = MyObserver(helper,cluster,product,record["independent_driver"])
            with closing(record["independent_driver"],probe.close):
                observation = probe.call("duplicate")
                a.same(observation,DUP,
                       "独立ドライバの主キー違反")
                record["native_error"] = observation
            a.same(obs.call("rows"),c1.plan.rows(c1.plan.SEED),"独立計測後の確定行")
        facts = []
        record["phase"] = "製品起動・要求照合"
        for section in sections:
            session = dict(launch="未起動")
            record["sessions"].append(session)
            facts += run_session(cluster,binary,version,product,obs,section,work,session)
        return facts


def compare(cluster, helper, binaries, report):
    baseline = {}
    for binary, version, prefix in zip(binaries,VERSIONS,("b","c")):
        for i,(name,sections) in enumerate(groups(),1):
            record = dict(version=version,group=name,started=a.a.now(), sessions=[],
                          observer=dict(launch="未起動"), independent_driver=dict(launch="未起動"))
            report["groups"].append(record)
            actual = group_run(cluster,helper,binary,version,name,sections,f"t13_{prefix}{i:02}",record)
            if prefix == "b":
                baseline[name] = actual
            else:
                a.same(actual,baseline[name],"版間の公開応答・拒否・回復・確定行")
            record.update(match=True,phase="群完了",ended=a.a.now())
        sessions = [s for g in report["groups"] if g["version"] == version for s in g["sessions"]]
        steps = [c for session in sessions for c in session["cases"]]
        rejected = sum(isinstance(c["observed"]["body"], str) for c in steps)
        counts = dict(groups=len([g for g in report["groups"] if g["version"] == version]),
                      starts=len(sessions), initializations=sum(s["initialized"] for s in sessions), gates=sum(s["gate_match"] for s in sessions),
                      business=len(steps), normal=len(steps)-rejected, rejected=rejected,
                      recoveries=sum("recover" in c["case"] for c in steps), snapshots=sum(c["match"] for c in steps))
        a.same(counts,dict(groups=13,starts=23,initializations=23,gates=23,business=76,normal=67,rejected=9,recoveries=9,snapshots=76),
               "版別の実施件数")
        families = dict(Counter(c["case"].split("-", 1)[0] for c in steps))
        a.same(families, dict(C01=4, C02=22, C03=12, C04=16, C05=2, C06=10, C07=2, C08=8),
               "固定ケース別の実施件数")
        report.setdefault("case_counts", {})[version] = families
        report.setdefault("totals",{})[version] = counts


def historical_manifest(commit, path, digest, count):
    manifest = c1.git("show", f"{commit}:{path}")
    need(hashlib.sha256(manifest).hexdigest() == digest, "受理時の一覧SHA-256")
    entries = manifest.decode().splitlines()
    need(len(entries) == count, "受理時の資材件数")
    for line in entries:
        expected, name = line.split("  ", 1)
        data = c1.git("show", f"{commit}:{name}")
        need(hashlib.sha256(data).hexdigest() == expected, "受理時の固定資材")


def materials(commit="HEAD"):
    root = c1.ROOT
    c1_list = (C1/"assets.sha256").relative_to(root)
    manifest = HERE/"assets.sha256"
    c2_list = manifest.relative_to(root)
    historical_manifest(START, c1_list, "19c22504d5e99b276ee911e8a8b7eb09f0bc9d6659d7df65c8412cca79f3dd3f", 8)
    historical_manifest(FIRST_MATERIALS, c2_list, "99d447ecc07b17878d9d9a2b3093a8139862a02235a96fb73261ca0cad7ef5b2", 10)
    # 先行17一覧は各受理時のGitオブジェクトと現行の共通資材を検査する。
    old_lists, old_entries, current_c1 = c1.verify_materials()
    need((old_lists, old_entries) == (17, 267), "既存一覧・件数")
    need(manifest.read_bytes() == c1.git("show", f"{commit}:{c2_list}"), "現行C-2の受理一覧")
    paths = [root/"main_test.go", C1/"assets.sha256", *[p for p in HERE.rglob("*")
             if p.is_file() and p != manifest and "__pycache__" not in p.parts]]
    a.same(sorted(manifest.read_text().splitlines()),
           sorted(a.a.digest(p)+"  "+str(p.relative_to(root)) for p in paths), "C-2資材")
    return dict(existing_lists=old_lists+1, existing_entries=old_entries+8, first_c2_entries=10,
                current_c1_entries=current_c1, entries=len(paths), sha256=a.a.digest(manifest))


def build(opts, instance):
    go = opts.go.resolve(strict=True)
    cache = instance.root / "compiler"
    clean = dict(env(instance.root), GOENV="off", GOWORK="off", GOTOOLCHAIN="local", GOPROXY="off",
                 GOSUMDB="off", GOMODCACHE=str(opts.module_cache.resolve(strict=True)), GOCACHE=str(cache), CGO_ENABLED="0")
    def run(*args):
        return subprocess.check_output([go,*args], cwd=c1.ROOT, env=clean, stderr=subprocess.DEVNULL, timeout=240).decode().strip()
    need(run("version") == "go version go1.27.4 darwin/arm64", "固定Go")
    need(run("list","-mod=readonly","-m","github.com/go-sql-driver/mysql") == "github.com/go-sql-driver/mysql v1.8.1", "固定ドライバ")
    binary = instance.root/"observer"
    run("build","-mod=readonly","-buildvcs=false","-trimpath","-o",str(binary),str(HERE/"observer/cmd"))
    shutil.rmtree(cache)
    return binary


def cleanup_ok(report):
    cl = report.get("cluster")
    if type(cl) is not dict or "cleanup_failure" in cl or not all(cl.get(k) is True for k in ("credentials_removed","removed")):
        return False
    if type(cl.get("admin_children")) is not list or not all(accepted.process_released(rec) for rec in cl["admin_children"]):
        return False
    server = cl.get("server")
    if not accepted.process_released(server):
        return False
    if server["launch"] == "起動済み" and not (server.get("exit") == 0 and cl.get("stop_owner_match") is True
                                               and cl.get("listener_released") is True):
        return False
    if type(report.get("groups")) is not list:
        return False
    for group in report["groups"]:
        if type(group) is not dict or not all(accepted.process_released(group.get(k), "観測器") for k in ("observer","independent_driver")):
            return False
        if type(group.get("sessions")) is not list or not all(accepted.process_released(p, "製品") for p in group["sessions"]):
            return False
    return True


def perform(opts, report, store):
    report.update(commit=opts.reviewed_commit, baseline_commit=a.BASE, product_commit=a.PRODUCT,
                  go="1.27.4", driver="v1.8.1")
    candidate, report["binaries"] = accepted.product_hashes(opts.baseline, store)
    tools = toolset()
    report.update(mysql_version="8.3.0", mysql_tool_hashes={name:a.a.digest(path) for name,path in tools.items()})
    instance = Instance(tools, report["cluster"])
    with accepted.report_privacy(report, instance.markers), closing(report["cluster"], instance.clean):
        resources(shutil.disk_usage(instance.root).free, memory_available())
        helper = build(opts, instance)
        report["observer_sha256"] = a.a.digest(helper)
        report["phase"] = "専用インスタンス初期化・接続先照合"
        instance.start()
        report["phase"] = "両版比較"
        compare(instance,helper,(opts.baseline.resolve(),candidate),report)
        report["phase"] = "後始末"


def reviewed_preflight(commit):
    need(re.fullmatch(r"[0-9a-f]{40}", commit), "受理コミット完全値")
    accepted.cli_preflight(commit)
    need(c1.git("rev-parse","--abbrev-ref","@{upstream}").strip() == b"origin/feature/sqlserver",
         "対象追跡先")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--reviewed-commit", required=True)
    for arg in ("baseline", "go", "module-cache"):
        parser.add_argument("--"+arg, type=Path, required=True)
    opts = parser.parse_args()
    os.umask(0o077)
    store = Path(pwd.getpwuid(os.getuid()).pw_dir)/"NyanQL-stage04-efb9386"
    return second_run(opts, store)


def verify_history(store_fd):
    names = [name for name in os.listdir(store_fd) if name.startswith("t13-c-live-")]
    need(names == [FIRST_DIRECTORY], "初回ディレクトリ以外の履歴又は初回欠落")
    first_fd = os.open(FIRST_DIRECTORY, os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=store_fd)
    try:
        need(os.fstat(first_fd).st_uid == os.getuid(), "初回保存先の所有")
        flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
        with os.fdopen(os.open("result.json", flags, dir_fd=first_fd), "rb") as original:
            info = os.fstat(original.fileno())
            need(stat.S_ISREG(info.st_mode) and info.st_uid == os.getuid() and info.st_nlink == 1,
                 "初回原本の所有・実体")
            need(hashlib.file_digest(original, "sha256").hexdigest() == FIRST_SHA256, "初回原本SHA-256")
    finally:
        os.close(first_fd)


def second_run(opts, store):
    need(store == store.resolve(strict=True), "保管先の実体")
    fd = os.open(store, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        owner = os.fstat(fd)
        need(owner.st_uid == os.getuid() and os.path.samestat(owner, store.lstat()), "保管先の所有")
        verify_history(fd)
        reviewed_preflight(opts.reviewed_commit)
        checked = materials(opts.reviewed_commit)
        # 資材の照合中に履歴・保管先が変わった場合も、新しい保存先を確保しない。
        need(store == store.resolve(strict=True) and os.path.samestat(owner, store.lstat()), "保管先の置換")
        verify_history(fd)
        name = "t13-c-live-" + secrets.token_hex(8)
        os.mkdir(name, 0o700, dir_fd=fd)
        dest = store/name/"result.json"
        report = dict(mode="live", started=a.a.now(), phase="事前確認", cluster={}, groups=[], assets=checked,
                      cleanup="未確認", privacy="未確認", status="failed")
        run_fd = os.open(name, os.O_NOFOLLOW | os.O_DIRECTORY, dir_fd=fd)
        try:
            out_fd = os.open("result.json", os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600, dir_fd=run_fd)
        finally:
            os.close(run_fd)
        with os.fdopen(out_fd, "w") as out:
            try:
                perform(opts, report, store)
                need(cleanup_ok(report), "後始末未確認")
                report.update(status="completed", phase="完了", privacy="PASS")
            except BaseException as exc:
                report["first_failure"] = reason(exc)
                if report["first_failure"] == "privacy":
                    report["privacy"] = "FAIL"
            finally:
                if any(g.get(k, {}).get("privacy") == "FAIL" for g in report["groups"]
                       for k in ("observer", "independent_driver")):
                    report["privacy"] = "FAIL"
                if cleanup_ok(report):
                    report["cleanup"] = "確認済み"
                report["ended"] = a.a.now()
                json.dump(report, out, ensure_ascii=False, indent=2)
        print(dest)
        return int(report["status"] != "completed")
    finally:
        os.close(fd)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (Stop, OSError):
        sys.exit("事前確認・排他・保管先を確認してください")
