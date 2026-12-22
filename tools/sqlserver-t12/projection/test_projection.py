"""読み取り専用射影試験の結果記録・停止対照。外部接続を使用しない。"""
import contextlib
import copy
import io
import json
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import projection as d


class ProjectionTests(unittest.TestCase):
    def test_asset_change(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(d, "ROOT", Path(tmp)):
            file = Path(tmp) / "fixture"
            file.write_text("SELECT 1;")
            manifest = Path(tmp) / "assets.sha256"
            manifest.write_text(d.a.digest(file) + "  fixture\n")
            digest = d.a.digest(manifest)
            self.assertEqual(d.verify_manifest(manifest, digest), {"fixture"})
            file.write_text("SELECT 2;")
            with self.assertRaises(d.a.Failure):
                d.verify_manifest(manifest, digest)
            manifest.write_text("")
            with self.assertRaises(d.a.Failure):
                d.verify_manifest(manifest, digest)

    def test_diagnostic_privacy(self):
        secret = "private-example"
        for raw in [secret.encode(), b'T12D_RECORD {"kind":"failure","data":"pri\\u0076ate-example"}']:
            with self.subTest(raw=raw), self.assertRaises(d.a.Failure):
                d.records(raw, [secret])
        self.assertEqual(d.records(b"other output\n", [secret]), [])

    def test_child_stop(self):
        for timeout, source in [(0.15, "import time;time.sleep(10)"), (5, "raise SystemExit(1)")]:
            report = {"forced": False}
            command = [sys.executable, "-c", source]
            self.assertFalse(d.collect(command, {}, "private-example", report, timeout))
            self.assertTrue(report["reaped"])
            self.assertEqual(report["forced"], timeout < 1)
            if timeout < 1:
                self.assertEqual(report["reason"], "期限超過")

    def test_child_interrupt(self):
        report = {"forced": False}
        # 子から親へ割込みを通知し、期限待ちに依存せず回収を確認する。
        code = "import os,signal,sys,time;sys.stdin.buffer.read();os.kill(os.getppid(),signal.SIGINT);time.sleep(10)"
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertFalse(d.collect([sys.executable, "-c", code], {}, "private-example", report, 5))
        self.assertTrue(report["reaped"] and report["forced"])
        self.assertEqual(report["reason"], "中断")

    def test_partial_report(self):
        prefix = 'T12D_RECORD {"kind":"phase","data":"接続・照合"}'
        source = "import sys;sys.stdout.write(" + repr(prefix + '\nT12D_RECORD {"kind":') + ")"
        report = {"forced": False}
        self.assertFalse(d.collect([sys.executable, "-c", source], {}, "private-example", report, 5))
        self.assertEqual(report["events"], [{"kind":"phase","data":"接続・照合"}])
        self.assertTrue(report["partial_output"] and report["reaped"])

    def test_stopped_and_completed_traces(self):
        cases = json.loads((d.HERE / "cases.json").read_bytes())
        identity = dict(DBMatch=True, LoginMatch=True, ProductMatch=True, SPID=51, Encryption="未観測")
        pairs = [("phase", "接続・照合"), ("observer", identity), ("product", dict(identity, SPID=52))]
        for c in cases:
            match = dict(ColumnCount=True, Aliases=True, RowCount=True, PositionValues=True)
            routes = [dict(Name=name, ShapeMatch=True, ValuesMatch=True) for name in
                      ("HTTP", "JSON-RPC", "内部API", "nyanCallMe", "nyanRunSQL", "MCP HTTP/via_sql",
                       "MCP HTTP/via_api", "MCP stdio/via_api", "MCP stdio/via_sql")]
            raw = dict(RowsErr="正常", Close="正常", ExtraRow=False, ExtraSet=False,
                       Columns=[dict(Name=n or "", Position=j) for j, n in enumerate(c["columns"], 1)],
                       Rows=[[dict(Known=True, Value=v) for v in row] for row in c["rows"]])
            case = dict(Case={"ID": c["id"]}, Routes=routes, Comparison=match, Raw=raw)
            pairs.extend([("begin", c["id"]), ("case", case)])
        pairs.extend([("finished", len(cases)), ("observer_closed", True), ("pool", True)])
        events = [{"kind": k, "data": v} for k, v in pairs]
        self.assertTrue(d.completed(events, cases))
        for end in range(len(events)):
            self.assertFalse(d.completed(events[:end], cases))
        for idx, key, value in [(1, "SPID", 52), (2, "DBMatch", False), (2, "Encryption", "FALSE")]:
            trial = copy.deepcopy(events)
            trial[idx]["data"][key] = value
            self.assertFalse(d.completed(trial, cases))
        self.assertFalse(d.completed(events[:-1] + [{"kind":"pool","data":False}], cases))


if __name__ == "__main__":
    unittest.main()
