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


def records(output, markers):
    a.inspect_private(output, markers)
    result = []
    kinds = {"phase", "observer", "product", "begin", "case", "failure", "finished", "observer_closed", "pool"}
    for line in output.splitlines():
        if line.startswith(PREFIX):
            payload = line[len(PREFIX):]
            a.inspect_private(payload, markers)
            event = json.loads(payload)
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


def completed(events, cases):
    kinds = ["phase", "observer", "product"]
    kinds += [kind for _ in cases for kind in ("begin", "case")]
    kinds += ["finished", "observer_closed", "pool"]
    if [e["kind"] for e in events] != kinds:
        return False
    identities = [e["data"] for e in events[1:3]]
    for i in identities:
        if not all(i[k] is True for k in ("DBMatch", "LoginMatch", "ProductMatch")):
            return False
        if type(i["SPID"]) is not int or not 1 <= i["SPID"] <= 32767 or i["Encryption"] not in ("TRUE", "未観測"):
            return False
    if identities[0]["SPID"] == identities[1]["SPID"]:
        return False
    return (cases_complete(events[3:-3], cases) and events[-3]["data"] == len(cases)
            and events[-2]["data"] is True and events[-1]["data"] is True)


def cases_complete(events, cases):
    if [e["kind"] for e in events] != [k for _ in cases for k in ("begin", "case")]:
        return False
    expected_routes = {"HTTP", "JSON-RPC", "内部API", "nyanCallMe", "nyanRunSQL",
                       "MCP HTTP/via_api", "MCP HTTP/via_sql", "MCP stdio/via_api", "MCP stdio/via_sql"}
    for idx, case in enumerate(cases):
        begin, data = [e["data"] for e in events[2*idx:2*idx+2]]
        if begin != case["id"] or data["Case"]["ID"] != begin or len(data["Routes"]) != 9:
            return False
        if {r["Name"] for r in data["Routes"]} != expected_routes:
            return False
        if not all(r["ShapeMatch"] is True and r["ValuesMatch"] is True for r in data["Routes"]):
            return False
        if not all(data["Comparison"][key] is True for key in ("ColumnCount", "Aliases", "RowCount", "PositionValues")):
            return False
        raw = data["Raw"]
        if raw["ExtraRow"] is not False or raw["ExtraSet"] is not False:
            return False
        if [col["Position"] for col in raw["Columns"]] != list(range(1, len(case["columns"]) + 1)):
            return False
        if any(want is not None and want != col["Name"] for want, col in zip(case["columns"], raw["Columns"])):
            return False
        values = [[v["Value"] for v in row] for row in raw["Rows"]]
        if (values != case["rows"] or any(v["Known"] is not True or type(v["Value"]) is bool
                                         for row in raw["Rows"] for v in row)):
            return False
        if raw["RowsErr"] != "正常" or raw["Close"] != "正常":
            return False
    return True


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
    if proc.returncode == 0 and cases_complete(report["events"], cases):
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
    report["events"] = records(output, markers)
    first = next((e["data"] for e in report["events"] if e["kind"] == "failure"), None)
    if first:
        report["first_failure"] = first
    return report["child_exit"] == 0 and not report["forced"] and not report.get("partial_output")


def live(commit):
    require(re.fullmatch("[a-f0-9]{40}", commit) and (platform.system(), platform.machine()) == ("Darwin", "arm64"),
            "受理コミット・実行環境")
    hashes = verify(commit)
    t11.live_environment()
    dest = Path(tempfile.mkdtemp(prefix="t12-d-projection-", dir=b.ROOT)) / "result.json"
    report = dict(mode="live-select", commit=commit, product=a.PRODUCT, candidate=a.VERSION, hashes=hashes,
                  go="1.27.4", driver="v1.12.0", started=a.now(), os=platform.mac_ver()[0], cpu=platform.machine(),
                  tls="暗号化必須・専用CA・証明書検証有効", events=[], forced=False, status="未完了",
                  privacy="未確認", cleanup="未確認")
    print("結果保存先", dest, flush=True)
    markers = [b.DB, t11.t05.t03.LOGIN]
    work = None
    try:
        with tempfile.TemporaryDirectory(prefix="t12-d-") as tmp:
            work = Path(tmp)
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
            cases = json.loads((HERE / "cases.json").read_bytes())
            if ok and completed(report["events"], cases):
                report.update(status="調査完了", product_verdict="仕様判断待ち", privacy="PASS")
            else:
                report.setdefault("reason", report.get("first_failure", "試験未完了"))
    except (Exception, KeyboardInterrupt) as exc:
        if isinstance(exc, a.Failure) and str(exc) == "privacy":
            report.update(privacy="FAIL", events=[], reason="privacy")
        elif isinstance(exc, KeyboardInterrupt):
            report.setdefault("reason", "中断")
        else:
            report.setdefault("reason", "事前確認・実行・後始末の停止")
    finally:
        report.update(ended=a.now(), fixtures_removed=work is not None and not work.exists())
        tail = [(e["kind"], e["data"]) for e in report["events"][-2:]]
        if report["fixtures_removed"] and report.get("reaped") and tail == [("observer_closed", True), ("pool", True)]:
            report["cleanup"] = "確認済み"
        saved = b.save(dest, report, markers)
    return 0 if saved and report["status"] == "調査完了" and report["cleanup"] == "確認済み" else 1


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
