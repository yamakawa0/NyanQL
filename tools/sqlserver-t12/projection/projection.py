"""T12-D。レビュー対象ソースから作った専用Go試験を読み取り専用で起動する。"""
import hashlib
import json
import os
import platform
import re
import signal
import subprocess
import sys
import tempfile
from pathlib import Path

from evidence import cases_complete, fields

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent))
import offline as accepted

ROOT, a, b, t11 = accepted.ROOT, accepted.a, accepted.b, accepted.t11
require = accepted.require
BASE = "492f07c5136a10b3e7025f9c772fab1f8f31ccfb"
A_MANIFEST = "a61f0081aa167844c2bad682e47241a30f4ca570803e7bf75f8d4beef5e155a6"
PREFIX = b"T12D_RECORD "


def git(*args, cwd=ROOT):
    return subprocess.check_output(["git", *args], cwd=cwd, timeout=60, stderr=subprocess.DEVNULL)


def verify_manifest(path, digest, historical=None):
    require(a.digest(path) == digest, "資材一覧不一致")
    lines = path.read_text().splitlines()
    names = set()
    for line in lines:
        expected, name = line.split("  ", 1)
        require(name not in names, "資材重複")
        names.add(name)
        if historical and name == "main_test.go":
            actual = hashlib.sha256(git("show", historical + ":" + name)).hexdigest()
        else:
            actual = a.digest(ROOT / name)
        require(actual == expected, "個別資材不一致")
    return names


def verify(commit=None):
    if commit:
        t11.t09.git_check(commit)
    result = t11.t05.verify()
    for stage, (rev, sha) in {**t11.PRIOR, "t11": (accepted.T11_COMMIT, accepted.T11_MANIFEST),
                              "t12": (BASE, A_MANIFEST)}.items():
        path = HERE.parents[1] / ("sqlserver-" + stage) / "assets.sha256"
        verify_manifest(path, sha, rev)
        result[stage] = sha
    manifest = HERE / "assets.sha256"
    digest = a.digest(manifest)
    if commit:
        require(git("ls-remote", "--exit-code", "origin", "refs/heads/feature/sqlserver").decode().split()
                == [commit, "refs/heads/feature/sqlserver"], "リモート先端")
        require(hashlib.sha256(git("show", commit + ":" + str(manifest.relative_to(ROOT)))).hexdigest()
                == digest, "受理資材一覧")
    names = verify_manifest(manifest, digest)
    expected = {p for p in HERE.iterdir() if p.is_file() and p != manifest}
    expected.update([ROOT / "main_test.go", HERE.parent / "assets.sha256"])
    require(names == {str(p.relative_to(ROOT)) for p in expected}, "資材集合")
    git("diff", "--exit-code", a.PRODUCT, "--", "main.go", "internal", "go.mod", "go.sum")
    result["projection_manifest"] = digest
    return result


def offline_a():
    # 当時のmain_test.goを含むGitオブジェクトを同じ履歴から取得。一時作業先だけで実行。
    with tempfile.TemporaryDirectory(prefix="t12-a-history-") as tmp:
        clone = Path(tmp) / "repo"
        git("clone", "--quiet", "--shared", "--no-checkout", "--", str(ROOT), str(clone))
        git("checkout", "--quiet", "--detach", BASE, cwd=clone)
        subprocess.run([sys.executable, "-EsB", "tools/sqlserver-t12/offline.py", "offline"],
                       cwd=clone, check=True, timeout=120)


def unique_keys(pairs):
    obj = dict(pairs)
    require(len(obj) == len(pairs), "記録フィールド重複")
    return obj


def records(output, markers, result=None):
    a.inspect_private(output, markers)
    if result is None:
        result = []
    kinds = {"phase", "observer", "product", "begin", "case", "failure", "finished", "observer_closed", "pool"}
    for line in output.splitlines():
        if line.startswith(PREFIX):
            payload = line[len(PREFIX):]
            a.inspect_private(payload, markers)
            event = json.loads(payload, object_pairs_hook=unique_keys)
            require(type(event) is dict and set(event) == {"kind", "data"} and event["kind"] in kinds, "記録形式")
            # JSONエスケープの内側にある秘密値も検査する。
            stack = [event]
            while stack:
                item = stack.pop()
                if isinstance(item, dict):
                    stack.extend(item.keys())
                    stack.extend(item.values())
                elif isinstance(item, list):
                    stack.extend(item)
                elif isinstance(item, str):
                    a.inspect_private(item, markers)
            result.append(event)
    return result


def observations_complete(events, cases):
    if len(events) != 4 + 2 * len(cases) or not all(fields(e, "kind data") for e in events):
        return False
    if events[0] != {"kind":"phase", "data":"接続・照合"} or [e["kind"] for e in events[1:3]] != ["observer", "product"]:
        return False
    for e in events[1:3]:
        identity = e["data"]
        if not fields(identity, "DBMatch LoginMatch ProductMatch SPID Version Edition Compatibility Encryption"):
            return False
        if (not all(identity[k] is True for k in ("DBMatch", "LoginMatch", "ProductMatch"))
                or identity["Version"] != "17.0.5065.9" or identity["Edition"] != "Standard Developer Edition (64-bit)"
                or type(identity["Compatibility"]) is not int or identity["Compatibility"] != 170
                or type(identity["SPID"]) is not int or not 1 <= identity["SPID"] <= 32767
                or identity["Encryption"] not in ("TRUE", "未観測")):
            return False
    return (events[1]["data"]["SPID"] != events[2]["data"]["SPID"] and events[-1]["kind"] == "finished"
            and type(events[-1]["data"]) is int and events[-1]["data"] == len(cases)
            and cases_complete(events[3:-1], cases))


def released(events):
    names = ("observer_closed", "pool")
    if len(events) < 2 or not all(fields(e, "kind data") for e in events):
        return False
    return ([e["kind"] for e in events if e["kind"] in names] == list(names)
            and all(e["kind"] == name and e["data"] is True for e, name in zip(events[-2:], names)))


def completed(events, cases):
    return released(events) and observations_complete(events[:-2], cases)


def offline_projection():
    hashes = verify()
    cases = json.loads((HERE / "cases.json").read_bytes())
    report = dict(mode="offline-probe", started=a.now(), hashes=hashes, status="未完了", events=[])
    dest = Path(tempfile.mkdtemp(prefix="t12-d-offline-")) / "result.json"
    env = dict(os.environ, NYANQL_T12D_MODE="offline-report", GOPROXY="off", GOTOOLCHAIN="local", GOWORK="off")
    proc = subprocess.run(["go", "test", "-mod=readonly", "-count=1", "-timeout=90s", "-v",
                           "-run", "^TestT12DProjectionOffline$", "."], cwd=ROOT, env=env,
                          stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=120)
    markers = [b.DB, t11.t05.t03.LOGIN]
    report.update(events=records(proc.stdout, markers), exit_code=proc.returncode, ended=a.now())
    if proc.returncode == 0 and cases_complete(report["events"], cases, offline=True):
        report.update(status="調査完了", product_verdict="仕様判断待ち")
    saved = b.save(dest, report, markers)
    print("計測結果", dest)
    return 0 if saved and report["status"] == "調査完了" else 1


def collect(command, env, password, report, timeout):
    # 生ログは保存しない。タイムアウト・割込みでも子を回収し、完了する前の観測だけを残す。
    with subprocess.Popen(command, cwd=ROOT, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          stderr=subprocess.DEVNULL, start_new_session=True) as child:
        report["pid"] = child.pid
        try:
            output, _ = child.communicate(json.dumps(password).encode(), timeout=timeout)
        except (subprocess.TimeoutExpired, KeyboardInterrupt) as exc:
            report["reason"] = "中断" if isinstance(exc, KeyboardInterrupt) else "期限超過"
            child.kill()
            output, _ = child.communicate()
            report["forced"] = True
        finally:
            if child.poll() is None:
                child.kill()
                report["forced"] = True
            report.update(child_exit=child.wait(), reaped=True)
    markers = [password, b.DB, t11.t05.t03.LOGIN]
    if output and not output.endswith(b"\n"):
        # 書きかけの末尾は保存しない。受信済みの完全な記録は引き続き確認できる。
        a.inspect_private(output, markers)
        output = output[:output.rfind(b"\n") + 1]
        report["partial_output"] = True
        report.setdefault("reason", "出力の途中終了")
    report["events"] = []
    records(output, markers, report["events"])
    report["stream_complete"] = not report.get("partial_output", False)
    return report["child_exit"] == 0 and not report["forced"] and not report.get("partial_output")


def live(commit):
    require(re.fullmatch("[a-f0-9]{40}", commit) and (platform.system(), platform.machine()) == ("Darwin", "arm64"),
            "受理コミット・実行環境")
    hashes = verify(commit)
    cases = json.loads((HERE / "cases.json").read_bytes())
    count = 4 + 2 * len(cases)
    t11.live_environment()
    dest = Path(tempfile.mkdtemp(prefix="t12-d-projection-", dir=b.ROOT)) / "result.json"
    report = dict(mode="live-select", commit=commit, product=a.PRODUCT, candidate=a.VERSION, hashes=hashes,
                  go="1.27.4", driver="v1.12.0", started=a.now(), os=platform.mac_ver()[0], cpu=platform.machine(),
                  tls="暗号化必須・専用CA・証明書検証有効", events=[], forced=False, status="未完了",
                  privacy="未確認", cleanup="未確認")
    print("結果保存先", dest, flush=True)
    markers = [b.DB, t11.t05.t03.LOGIN]
    report["observations_complete"] = False
    work = None
    work_finished = False
    try:
        with tempfile.TemporaryDirectory(prefix="t12-d-") as tmp:
            work = Path(tmp)
            try:
                binary = work / "projection.test"
                subprocess.run(["go", "test", "-mod=readonly", "-c", "-o", str(binary), "."], cwd=ROOT,
                               timeout=240, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True)
                report["test_binary_sha256"] = a.digest(binary)
                require(verify(commit) == hashes, "ビルド後の照合")
                t11.live_environment()
                password = b.read_password()
                markers.append(password)
                args = [str(binary), "-test.run=^TestT12DLiveProjection$", "-test.timeout=240s", "-test.v"]
                env = {"HOME": str(Path.home()), "TMPDIR": tmp, "NYANQL_T12D_MODE": "reviewed-select"}
                ok = collect(args, env, password, report, 245)
                if not ok:
                    report.setdefault("reason", "子プロセス異常終了")
            except (Exception, KeyboardInterrupt) as exc:
                if isinstance(exc, a.Failure) and str(exc) == "privacy":
                    report.update(privacy="FAIL", events=[], reason="privacy")
                else:
                    report.setdefault("reason", "中断" if isinstance(exc, KeyboardInterrupt) else "事前確認・実行・記録の停止")
            events = report["events"]
            report["observations_complete"] = observations_complete(events[:count], cases)
            if not report["observations_complete"] or len(events) != count + 2:
                report.setdefault("reason", "試験記録不一致")
            # 子が書いた最初のfailureは後続の通信・終了処理より先に発生している。
            for e in report["events"]:
                if e["kind"] == "failure":
                    reason = e["data"] if isinstance(e["data"], str) and e["data"] else "失敗記録の形式異常"
                    report.update(first_failure=reason, reason=reason)
                    break
        work_finished = True
    except (Exception, KeyboardInterrupt) as exc:
        reason = "中断" if isinstance(exc, KeyboardInterrupt) else "一時資材終了処理の異常"
        if work is not None:
            report["cleanup_failure"] = reason
        report.setdefault("reason", reason)

    report["fixtures_removed"] = False
    if work is not None:
        try:
            work.lstat()
        except FileNotFoundError:
            report["fixtures_removed"] = True
        except (OSError, KeyboardInterrupt):
            report.setdefault("cleanup_failure", "一時資材の不存在未確認")
    if (work_finished and report["fixtures_removed"] and report.get("reaped") is True
            and report.get("stream_complete") is True and released(report["events"])):
        report["cleanup"] = "確認済み"
    else:
        report.setdefault("cleanup_failure", "後始末未確認")
        report.setdefault("reason", report["cleanup_failure"])
    if (report["observations_complete"] and report["cleanup"] == "確認済み" and "reason" not in report
            and report.get("child_exit") == 0 and report["forced"] is False):
        report.update(status="調査完了", product_verdict="仕様判断待ち", privacy="PASS")
    report["ended"] = a.now()
    saved = b.save(dest, report, markers)
    return 0 if saved and report["status"] == "調査完了" else 1


if __name__ == "__main__":
    def interrupt(*_):
        raise KeyboardInterrupt
    for sig in (signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, interrupt)
    os.umask(0o077)
    try:
        args = sys.argv[1:]
        if args == ["offline-a"]:
            offline_a()
        elif args == ["offline"]:
            sys.exit(offline_projection())
        elif args == ["verify"]:
            print("固定資材の照合完了", verify()["projection_manifest"])
        elif len(args) == 2 and args[0] == "live":
            sys.exit(live(args[1]))
        else:
            sys.exit("モード・引数不正")
    except (Exception, KeyboardInterrupt):
        sys.exit("事前確認または予行で停止")
