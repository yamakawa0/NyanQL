"""受理済みC01〜C08の判定器に異常を渡す。Goのoverlayは一時ファイルにだけ適用する。"""
import json
import subprocess
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
SOURCE = ROOT / "main_test.go"
OVERLAP = "u, v := a.first(t), b.first(t)\n\t\t\tt08Overlap(t, u, v)"
WAIT = "t08AwaitWaiters(t, g.ctx, before, waiting)"
FAULTS = [
    ("同時性なし", "C01", OVERLAP, OVERLAP.replace("t08Overlap", "close(a.release); a.wait(t); t08Overlap"),
     "2つの異なる接続で実行の重なりを確認できません"),
    ("接続上限超過", "C01", OVERLAP, OVERLAP.replace("t08Overlap", """
        pool.SetMaxOpenConns(3)
        defer pool.SetMaxOpenConns(2)
        extra, err := pool.Conn(g.ctx)
        if err != nil { t.Fatal("故障注入用接続") }
        defer extra.Close()
        t08Overlap"""), "2つの異なる接続で実行の重なりを確認できません"),
    ("待機未成立", "C06", WAIT, "close(a.release); a.wait(t); for _, w := range waiting { w.wait(t) }; " + WAIT,
     "接続待機中 Open/InUse"),
    ("取消し対象違い", "C07", "waiting[0].cancel()", "a.cancel()", "明示取消し・空本文・Query0回・Exec0回を期待"),
    ("回復値不一致", "C08", "writeTestFile(t, f.health, r03LiveHealth)",
     'writeTestFile(t, f.health, strings.Replace(r03LiveHealth, "1 AS", "2 AS", 1))', "回復要求の値1・トランザクション数0・状態0のいずれかが不一致"),
    ("後始末未確認", "C04", "err = observer.QueryRowContext(ctx, q, name).Scan(&count)",
     "err = observer.QueryRowContext(ctx, q, name).Scan(&count); count = 1", "C04 DROP後の存在件数 期待0 実測1"),
]


def main():
    prefix, marker, suite = SOURCE.read_text().partition("func t08MakeFiles(")
    if not marker:
        raise SystemExit("C01〜C08の資材が見つからない")
    with tempfile.TemporaryDirectory(prefix="t08-faults-") as directory:
        copy = Path(directory) / SOURCE.name
        overlay = copy.with_name("overlay.json")
        overlay.write_text(json.dumps({"Replace": {str(SOURCE): str(copy)}}))
        for name, case, old, new, message in FAULTS:
            if suite.count(old) != 1:
                raise SystemExit("試験資材の照合失敗　" + name)
            copy.write_text(prefix + marker + suite.replace(old, new))
            test = "TestR07ConcurrencyPlan/" + case
            result = subprocess.run(["go", "test", "-mod=readonly", "-count=1", "-timeout=60s", "-vet=off",
                                     "-overlay", str(overlay), "-run", "^TestR07ConcurrencyPlan$/^" + case + "$",
                                     "-json", "."], cwd=ROOT, capture_output=True, timeout=180)
            events = [json.loads(line) for line in result.stdout.splitlines()]
            lines = [e.get("Output", "") for e in events if e.get("Test") == test]
            if (result.returncode != 1 or not any(e.get("Test") == test and e["Action"] == "fail" for e in events)
                    or not any(message in line for line in lines)):
                raise SystemExit("所定の異常を検出できない　" + name)
            print(name + "　所定の判定で拒否", flush=True)


if __name__ == "__main__":
    main()
