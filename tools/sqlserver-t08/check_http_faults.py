"""合流済みの2要求を両順序で解放し、違反側の誤引数を固定期待値で識別する。"""
import json
from pathlib import Path
import shutil
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[2]
SOURCE = "stage04_t08_test.go"
TEST = "TestT08HTTPIsolation"
ORDERS = ("good_first", "bad_first")
BAD = '{"key1":41,"label1":"取消一","key2":41,"label2":"取消二"}'
FAULTS = [
    ("先頭SELECTに31", {"gate_key": 31}, ("SELECT引数", "SELECT返却行")),
    ("INSERT1に正常一", {"label1": "正常一"}, ("INSERT1引数",)),
    ("INSERT2に正常二", {"label2": "正常二"}, ("INSERT2引数",)),
    ("INSERT2に既存10", {"key2": 10}, ("INSERT2引数",)),
    ("要求の両キーを42", {"key1": 42, "key2": 42}, ("SELECT引数", "SELECT返却行", "INSERT1引数", "INSERT2引数")),
]


def replace_once(text, old, new):
    if text.count(old) != 1:
        raise ValueError("異常注入位置")
    return text.replace(old, new)


def run_cases(root, verify):
    source = (root / SOURCE).read_text()
    definition = "func " + TEST + "(t *testing.T) {"
    source = replace_once(source, definition, definition + """
        t.Run("good_first", func(t *testing.T) { orderedTrial(t,true) })
        t.Run("bad_first", func(t *testing.T) { orderedTrial(t,false) })
    }
    func orderedTrial(t *testing.T, goodFirst bool) {""")
    source = replace_once(source, "close(good.release)\n\tclose(bad.release)", """
        if goodFirst { close(good.release); good.wait(t); close(bad.release) } else {
            close(bad.release); bad.wait(t); close(good.release)
        }""")
    source = replace_once(source, "r03LiveInUse(t, pool, 0)", 'r03LiveInUse(t, pool, 0); t.Log("回復・確定行・接続返却の検査完了")')
    with tempfile.TemporaryDirectory(prefix="t08-http-") as tmp:
        work = Path(tmp)
        fixtures = work / "fixture"
        fixtures.mkdir()
        for name in ("api.json", "gate.sql", "first.sql", "second.sql", "read.js", "write.js", "lookup.sql"):
            shutil.copyfile(root / "tools/sqlserver-t08" / name, fixtures / name)
        gate = fixtures / "gate.sql"
        original_gate = gate.read_text()
        source = replace_once(source, 'filepath.Join("tools", "sqlserver-t08", "api.json")', json.dumps(str(fixtures / "api.json")))
        modified = work / SOURCE
        overlay = work / "overlay.json"
        overlay.write_text(json.dumps({"Replace": {str(root / SOURCE): str(modified)}}))
        for name, changes, reasons in FAULTS:
            trial = source
            sql = original_gate
            if "gate_key" in changes:
                # SELECTだけ別入力にし、同じ要求のINSERTのキーはそのまま渡す。
                sql = replace_once(sql, "/*key1*/", "/*gate_key*/")
                trial = replace_once(trial, 'handle(`{"key1":31,', 'handle(`{"gate_key":31,"key1":31,')
            gate.write_text(sql)
            body = json.loads(BAD)
            body.update(changes)
            trial = replace_once(trial, 'handle(`' + BAD + '`, 500)', 'handle(`' + json.dumps(
                body, ensure_ascii=False, separators=(",", ":")) + '`, 500)')
            modified.write_text(trial)
            result = subprocess.run(["go", "test", "-mod=readonly", "-count=1", "-timeout=60s", "-vet=off",
                                     "-overlay", str(overlay), "-run", "^" + TEST + "$", "-json", "."],
                                    cwd=root, capture_output=True, timeout=180)
            events = [json.loads(line) for line in result.stdout.splitlines()]
            verify(result.returncode, events, reasons)
            print(name + "　両順序の判定を確認", flush=True)


def rejected(code, events, reasons):
    if code != 1 or any("panic:" in e.get("Output", "") or "プールの終了" in e.get("Output", "") for e in events):
        raise SystemExit("異常対照の終了状態が不一致")
    for order in ORDERS:
        sub = [e for e in events if e.get("Test") == TEST + "/" + order]
        findings = [e["Output"].strip().split(": ", 1)[-1] for e in sub
                    if e["Action"] == "output" and "HTTP違反側 " in e["Output"]]
        if (not any(e["Action"] == "fail" for e in sub)
                or not any("回復・確定行・接続返却の検査完了" in e.get("Output", "") for e in sub)
                or sorted(findings) != sorted("HTTP違反側 " + reason for reason in reasons)):
            raise SystemExit("要求別照合の失敗箇所が不一致　" + order)


if __name__ == "__main__":
    run_cases(ROOT, rejected)
