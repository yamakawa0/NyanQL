"""T13-B-2。レビュー済みコミットを指定した場合だけ専用クラスタで2版を比較する。"""
import argparse
import contextlib
import dataclasses
import fcntl
import hashlib
import json
import os
from pathlib import Path
import platform
import pwd
import selectors
import secrets
import shutil
import subprocess
import sys
import tempfile
import time

from cluster import Cluster, Stop, env, need, toolset, spawn
from fixture import Observer, a, make_target, native_types, pg, product_files, product_pid, reason

HERE = Path(__file__).resolve().parent
BASE_HASH = "37c5787d28a306fcd7711040432c2a260cc58fd3291e0f16b3a8f78379b467d9"
VERSIONS = ("v1.0.25", "sqlserver-test-efb9386")


@contextlib.contextmanager
def closing(record, action):
    """後始末の失敗を元の例外から分離する。"""
    try:
        yield
    finally:
        first = sys.exc_info()[1]
        try:
            action()
        except BaseException as exc:
            record["cleanup_failure"] = reason(exc)
            if first is None:
                raise


def materials():
    old, count = pg.verify_materials()
    manifest = HERE / "assets.sha256"
    previous = "cb1deea340505e17645bbd5a8509b388121c078a:"
    prior_manifest = pg.git("show", previous + str(manifest.relative_to(pg.ROOT)))
    prior_sha = hashlib.sha256(prior_manifest).hexdigest()
    need(prior_sha == "a837428dbd2f9ca197557dfc3a22b5f4066bf6bbb4493a63052d1ce21acb993a", "修正前B-2一覧")
    for line in prior_manifest.decode().splitlines():
        expected, name = line.split("  ", 1)
        need(hashlib.sha256(pg.git("show", previous + name)).hexdigest() == expected, "修正前B-2資材")
    paths = ["tools/sqlserver-t13-postgres/assets.sha256"]
    paths += [str(p.relative_to(pg.ROOT)) for p in HERE.rglob("*") if p.is_file()
              and p != manifest and "__pycache__" not in p.parts]
    measured = sorted(a.a.digest(pg.ROOT / p) + "  " + p for p in paths)
    a.same(measured, sorted(manifest.read_text().splitlines()), "B-2資材")
    need(a.a.digest(pg.HERE / "assets.sha256") ==
         "8bafb9373b332e877bd98845189905dc6dcecfc3a3bb82b6dbd885f87cd6834e", "受理済みB-1一覧")
    return dict(existing=old, b1_entries=count, prior_b2_manifest=prior_sha,
                b2_entries=len(paths), b2_manifest=a.a.digest(manifest))


def product_hashes(baseline, store):
    candidate = store / "extracted/release_package/NyanQL"
    files = {"baseline": (baseline, BASE_HASH), "candidate": (candidate, a.CANDIDATE),
             "zip": (store / "NyanQL_macos-arm64.zip", a.ZIP)}
    actual = {}
    for name, (file, expected) in files.items():
        need(file.is_file() and not file.is_symlink(), "固定資材の実体")
        actual[name] = a.a.digest(file)
        need(actual[name] == expected, "固定資材SHA-256")
    return candidate, actual


def cli_preflight(commit):
    need(platform.system() == "Darwin" and platform.machine() == "arm64" and os.getuid() != 0, "専用Macの一般権限")
    need(pg.git("symbolic-ref", "--short", "HEAD").strip() == b"feature/sqlserver" and
         pg.git("rev-parse", "HEAD").decode().strip() == commit and
         pg.git("rev-parse", "@{upstream}").decode().strip() == commit and
         not pg.git("status", "--porcelain"), "レビュー済みGit状態")


def build_observer(go, cache, cluster):
    go = go.resolve(strict=True)
    build_home = cluster.root / "build-home"
    build_home.mkdir(mode=0o700)
    clean = dict(env(build_home), GOPROXY="off", GOSUMDB="off", GOENV="off", GOWORK="off",
                 GOTOOLCHAIN="local", GOMODCACHE=str(cache.resolve(strict=True)),
                 GOCACHE=str(cluster.root / "buildcache"), CGO_ENABLED="0")
    def run(args):
        return subprocess.check_output([go, *args], cwd=pg.ROOT, env=clean,
                                       stderr=subprocess.DEVNULL, timeout=120).decode().strip()
    need(run(["version"]) == "go version go1.27.4 darwin/arm64", "Go版")
    need(run(["list","-mod=readonly","-m","github.com/lib/pq"]) == "github.com/lib/pq v1.10.9", "固定lib/pq")
    path = cluster.root / "observer"
    run(["build", "-mod=readonly", "-trimpath", "-o", str(path), str(HERE / "observer/main.go")])
    shutil.rmtree(cluster.root / "buildcache")
    return path


def call(number, op, route, args, reject=False):
    values = dict(op=op, route=route, input=args)
    if reject:
        del values["route"]
    return a.b.request("tools/call", number, name="entry", arguments=values)


def safe_snapshot(rows, cases):
    # 予期しないDB値は原文を保存しない。既知の値でも位置・件数による不一致は残す。
    labels = set(pg.plan.SEED.values())
    keys = set(pg.plan.SEED)
    for case in cases:
        labels.update(case.state.values())
        keys.update(case.state)
    return [dict(id=r["id"] if r["id"] in keys else "範囲外",
                 label=r["label"] if r["label"] in labels else "期待外") for r in rows]


def difference(want, got, path="$"):
    """未知の列名・値を記録せず、最初に合わない固定フィールドと相違の種類を示す。"""
    if type(want) is not type(got):
        return dict(path=path, mismatch="型", expected=type(want).__name__, actual=type(got).__name__)
    if isinstance(want, dict):
        if set(want) != set(got):
            return dict(path=path, mismatch="項目", missing=sorted(set(want)-set(got)),
                        extra_count=len(set(got)-set(want)))
        pairs = [(f"{path}.{key}", value, got[key]) for key,value in want.items()]
    elif isinstance(want, list):
        if len(want) != len(got):
            return dict(path=path, mismatch="件数", expected=len(want), actual=len(got))
        pairs = [(f"{path}[{i}]", value, got[i]) for i,value in enumerate(want)]
    else:
        return None if want == got else dict(path=path,mismatch="値")
    for field,left,right in pairs:
        detail = difference(left,right,field)
        if detail:
            return detail
    return None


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
            identity = dict(db=target["DB"], role=target["Role"], version=140012, cluster=target["Cluster"],
                            local_socket=True, pid=pid)
            rows = [identity]
            case = dataclasses.replace(case,want=rows if case.route=="direct" else dict(success=True,status=200,result=rows))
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
            step["update_events"] = sum(e.get("msg")=="sql_mutation_completed" for e in events)
            step["progress_match"] = [e.get("message") for e in events if e.get("msg")=="script_console"] == case.markers
            raise
        io.mutation_row = None
        step["observed"] = facts
        rows = observer.call("rows")
        step["committed"] = safe_snapshot(rows,section)
        a.same(rows,pg.plan.rows(case.state),"要求後の全確定行")
        step["match"] = True
        # 動的項目はすでに上で全項目を個別照合。版間比較にはその判定を含める。
        normalized = dict(facts, body="接続先一致") if case.op == "engine" else facts
        checked.append([case.id,case.route,normalized,rows])
    io.finish()
    return checked


def run_session(cluster, binary, version, target, obs, section, work, record):
    need(product_pid(cluster,target) is None, "起動前の製品接続")
    record.update(cases=[], version=version, started=a.a.now(), eof=False, forced=False)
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
                io = a.Session(child,sel,cluster.markers)
                facts = drive(io,record,section,version,target,obs,lambda ticket=None:product_pid(cluster,target,ticket),cluster.check)
                record["eof"] = True
                return facts
        except BaseException as exc:
            record["first_failure"] = reason(exc)
            if record["cases"] and record.get("reaped") and obs.synced:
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
    record["phase"] = "専用DB・ロール・権限・OID"
    product, reader = make_target(cluster, db)
    record.update(db=db, oids=reader["OIDs"], roles=[product["Role"],reader["Role"]])
    work = cluster.root / db
    work.mkdir(mode=0o700)
    product_files(work,product,name,cluster.secret)
    record["phase"] = "観測接続・初期状態"
    obs = Observer(helper,cluster,reader,record["observer"])
    with closing(record["observer"],obs.close):
        a.same(obs.call("rows"),pg.plan.rows(pg.plan.SEED),"初期2行")
        if name == "read-child":
            record["phase"] = "独立ドライバ型・主キー違反"
            types = obs.call("types")
            record["native_difference"] = difference(native_types(),types)
            a.same(types,native_types(),"固定lib/pqの型・保存値")
            record["native_types"] = types
            probe = Observer(helper,cluster,product,record["independent_driver"])
            with closing(record["independent_driver"],probe.close):
                observation = probe.call("duplicate")
                a.same(observation,dict(code="23505",constraint="items_pkey",message_match=True,rollback=True),
                       "独立ドライバの主キー違反")
                record["native_error"] = observation
            a.same(obs.call("rows"),pg.plan.rows(pg.plan.SEED),"独立計測後の確定行")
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
        for i,(name,sections) in enumerate(pg.cases(),1):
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
        counts = dict(starts=len(sessions), gates=sum(s["gate_match"] for s in sessions),
                      business=len(steps), normal=len(steps)-rejected, rejected=rejected,
                      recoveries=sum("recover" in c["case"] for c in steps), snapshots=sum(c["match"] for c in steps))
        a.same(counts,dict(starts=23,gates=23,business=70,normal=61,rejected=9,recoveries=9,snapshots=70),
               "版別の実施件数")
        report.setdefault("totals",{})[version] = counts


@contextlib.contextmanager
def report_privacy(report, markers):
    try:
        yield
    finally:
        first = sys.exc_info()[1]
        encoded = json.dumps(report, ensure_ascii=False)
        failure_reason = reason(first) if first is not None else ""
        reason_contains_secret = any(value in failure_reason for value in markers)
        if reason_contains_secret or any(value in encoded for value in markers):
            # 異常な記録を保存する前に破棄する。
            report.clear()
            report.update(groups=[],cluster={},privacy="FAIL",cleanup="未確認")
            if first is None or reason_contains_secret:
                raise a.a.Failure("privacy")


def perform(opts, report, store):
    report["phase"] = "資材・実行環境"
    cli_preflight(opts.reviewed_commit)
    report.update(commit=opts.reviewed_commit, baseline_commit=a.BASE, product_commit=a.PRODUCT, assets=materials())
    candidate, hashes = product_hashes(opts.baseline,store)
    report["binaries"] = hashes
    paths = toolset()
    report.update(pg_version="14.12", pg_tools={k:dict(path=str(v),sha256=a.a.digest(v)) for k,v in paths.items()})
    cluster = Cluster(paths,report["cluster"])
    with report_privacy(report, cluster.markers), closing(report["cluster"],cluster.clean):
        # 観測器を起動前にビルドする。ビルド用ホームはクラスタの認証情報を含まない。
        helper = build_observer(opts.go,opts.module_cache,cluster)
        report["observer_sha256"] = a.a.digest(helper)
        report["phase"] = "専用クラスタ初期化・所有確認"
        cluster.start()
        report["phase"] = "基準版・固定候補の比較"
        compare(cluster,helper,(opts.baseline.resolve(),candidate),report)
        report["phase"] = "クラスタ後始末"


def process_released(record, kind=None):
    if not isinstance(record, dict) or "cleanup_failure" in record:
        return False
    if record.get("launch") in ("未起動", "起動失敗"):
        return (not {"pid", "exit", "reaped"}.intersection(record) and record.get("requests", []) == []
                and record.get("released", False) is False)
    if record.get("launch") != "起動済み" or type(record.get("pid")) is not int or record["pid"] <= 0:
        return False
    if record.get("reaped") is not True or type(record.get("exit")) is not int:
        return False
    if kind == "製品":
        return type(record.get("forced")) is bool
    if kind == "観測器":
        requests = record.get("requests")
        if type(requests) is not list or not requests or type(requests[-1]) is not dict:
            return False
        close = requests[-1]
        return (close.get("op") == "close" and close.get("send_state") == "送信済み"
                and close.get("received") is True and close.get("response_valid") is True
                and record.get("released") is True and record.get("stream_complete") is True
                and record.get("forced") is False and record["exit"] == 0)
    return True


def cleanup_confirmed(report):
    c = report.get("cluster")
    if type(c) is not dict or "cleanup_failure" in c or not all(c.get(k) is True for k in (
            "secret_files_removed", "credentials_removed", "socket_released", "removed")):
        return False
    children = c.get("admin_children")
    if type(children) is not list or not all(process_released(p) for p in children):
        return False
    server = c.get("server")
    if not process_released(server):
        return False
    if server["launch"] == "起動済み":
        if not (server["exit"] == 0 and type(c.get("postmaster_pid")) is int and c["postmaster_pid"] == server["pid"]
                and type(c.get("server_exit")) is int and c["server_exit"] == 0 and all(
                    c.get(k) is True for k in ("server_reaped", "stop_owner_match", "stopped_system_match"))):
            return False
    elif {"postmaster_pid", "server_reaped", "server_exit", "stop_owner_match", "stopped_system_match"}.intersection(c):
        return False
    if type(report.get("groups")) is not list:
        return False
    for group in report["groups"]:
        if type(group) is not dict or not all(process_released(group.get(key), "観測器") for key in ("observer", "independent_driver")):
            return False
        if type(group.get("sessions")) is not list or not all(process_released(p, "製品") for p in group["sessions"]):
            return False
    return True


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--reviewed-commit", required=True)
    p.add_argument("--baseline", type=Path, required=True)
    p.add_argument("--go",type=Path,required=True)
    p.add_argument("--module-cache",type=Path,required=True)
    opts = p.parse_args()
    os.umask(0o077)
    store = Path(pwd.getpwuid(os.getuid()).pw_dir) / "NyanQL-stage04-efb9386"
    need(store.is_dir() and store==store.resolve() and store.stat().st_uid==os.getuid(),"結果保管先")
    lock = os.open(store,os.O_RDONLY)
    try:
        fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
        dest = Path(tempfile.mkdtemp(prefix="t13-b-live-",dir=store)) / "result.json"
        report = dict(mode="live", started=a.a.now(), cluster={}, groups=[], privacy="未確認", cleanup="未確認")
        with dest.open("x",encoding="utf-8") as f:
            try:
                perform(opts,report,store)
                need(cleanup_confirmed(report), "後始末未確認")
                report.update(status="completed",phase="完了",privacy="PASS")
            except BaseException as exc:
                report.update(status="failed",first_failure=reason(exc))
                if reason(exc)=="privacy":
                    report["privacy"]="FAIL"
            finally:
                if any(g.get(key, {}).get("privacy") == "FAIL" for g in report["groups"]
                       for key in ("observer", "independent_driver")):
                    report["privacy"] = "FAIL"
                if cleanup_confirmed(report):
                    report["cleanup"]="確認済み"
                report["ended"]=a.a.now()
                json.dump(report,f,ensure_ascii=False,indent=2)
        print(dest)
        return int(report.get("status")!="completed" or report["cleanup"]!="確認済み")
    finally:
        os.close(lock)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (Stop,OSError):
        sys.exit("実施条件・排他・結果保管を確認してください")
