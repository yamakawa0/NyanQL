"""Go観測器の通常／race計測とPython親との実パイプ連携。DBは計測ドライバだけ。"""
import argparse
import json
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import tempfile
from types import SimpleNamespace
from unittest.mock import patch

from fixture import Observer, Stop, pg

HERE = Path(__file__).resolve().parent


def exchange(binary, root):
    peer = root / "pipe-peer"
    peer.write_text("#!/bin/sh\nexec " + shlex.quote(str(binary)) + " --pipe-peer\n")
    peer.chmod(0o700)
    target = dict(DB="t13_b01", Host="/private/tmp/t13b-mock/s", Role="t13_b01_r",
                  Password="a" * 48, Cluster="t13_" + "1" * 16, OIDs=[1,2,3,4])
    cl = SimpleNamespace(root=root, home=root, markers=[target["Password"]])
    for op in ("identity","rows","duplicate"):
        record = {}
        role = "t13_b01_p" if op == "duplicate" else "t13_b01_r"
        obs = Observer(peer, cl, dict(target, Role=role), record)
        try:
            actual = obs.call(op)
            want = {"identity": None, "rows": [{"id":1,"label":"日本語"}],
                    "duplicate": dict(code="23505",constraint="items_pkey",message_match=True,rollback=True)}[op]
            pg.a.same(actual, want, "Go模擬ドライバの応答")
        finally:
            obs.close()
        assert record["exit"] == 0 and record["stream_complete"] and record["released"] and record["reaped"]
        assert [r["op"] for r in record["requests"]] == ["config",op,"close"]
    for fault in ("partial","skipped"):
        record = {}
        obs = Observer(peer, cl, target, record)
        stdin = obs.child.stdin
        def inject(data):
            req = json.loads(data)
            if fault == "partial":
                stdin.write(data[:-1])
                stdin.close()
            else:
                req["id"] += 1
                stdin.write((json.dumps(req) + "\n").encode())
            return len(data)
        # 実際のGo子が異常入力を処理して終了する。応答や終了状態はモックしない。
        with patch.object(obs.child, "stdin", SimpleNamespace(write=inject, close=stdin.close)):
            try:
                obs.call("rows")
            except Stop:
                pass
            else:
                raise AssertionError("不正要求を受理")
        try:
            obs.close()
        except Stop:
            pass
        assert not obs.synced and not record["released"] and record["reaped"] and record["exit"] == 1
        assert record["requests"][-1]["response_valid"] is False


def run(race):
    with tempfile.TemporaryDirectory(prefix="t13-observer-") as tmp:
        root = Path(tmp).resolve()
        main = root / "main.go"
        test = root / "main_test.go"
        shutil.copyfile(HERE/"observer/main.go", main)
        shutil.copyfile(HERE/"observer/main_test.go.in", test)
        flags = ["-mod=readonly", *(["-race"] if race else [])]
        files = [str(main),str(test)]
        env = dict(os.environ, GOPROXY="off", GOTOOLCHAIN="local")
        for args in (["vet", *files], ["test", *flags, "-count=1", "-v", *files],
                     ["test", *flags, "-c", "-o", str(root/"peer"), *files]):
            subprocess.run(["go", *args], cwd=pg.ROOT, env=env, timeout=180, check=True)
        exchange(root/"peer", root)
        print("Python親・Go観測器　正常3条件、異常2条件成功")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--race", action="store_true")
    run(parser.parse_args().race)
