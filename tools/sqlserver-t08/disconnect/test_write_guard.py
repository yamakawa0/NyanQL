"""同じ要求の共有Tx照合、異常停止時の固定分類と証跡保護を検査する。"""
import json
import select
import subprocess
import unittest

from common import HERE, t05
from early import counts_and_progress, frame_shape
from test_cut_review import diagnostic_run


def frame(body, number=5, version="2.0"):
    return json.dumps(dict(jsonrpc=version, id=number, result=body)).encode() + b"\n"


def normal(body):
    return dict(content=[dict(type="text", text=json.dumps(body))], structuredContent=body)


class WriteGuardTests(unittest.TestCase):
    def test_actual_js_before_writes(self):
        # 各経路の実際のスクリプトを独立したJSコンテキストで動かす。
        script = r"""
const vm = require('node:vm'), fs = require('node:fs'), assert = require('node:assert/strict');
const load = file => fs.readFileSync(file, 'utf8');
const guard = load('tx_guard.js');
const good = {probe:1, spid:71, depth:1, state:1};
for (const logical_id of [201, 202, 501]) {
    const program = guard + '\n' + load(logical_id === 202 ? 'shared.js' : 'multi.js');
    function run(rows, counts, product=71, observer=59) {
        const calls = [], logs = [];
        let failed = false;
        try {
            vm.runInNewContext(program, {
                nyanAllParams:{logical_id, product_spid:product, observer_spid:observer},
                console:{log:msg => logs.push(msg)},
                nyanRunSQL(file, args) {
                    calls.push(file);
                    if (file === './health.sql') {
                        if (rows instanceof Error) throw rows;
                        return rows;
                    }
                    assert.equal(args.logical_id, logical_id);
                    return {rowsAffected:counts.shift()};
                },
                nyanCallMe(args) {
                    calls.push(args.api);
                    assert.equal(args.logical_id, logical_id);
                }
            });
        } catch (_) { failed = true; }
        return {calls, logs, failed};
    }
    const absent = {...good}; delete absent.spid;
    const invalid = [[], [good, good], null, [null], [absent], [{...good, extra:1}], new Error()];
    for (const [name, values] of Object.entries({probe:[0,true],spid:[0,32768,'71',true,71.5,72,59],
            depth:[0,2,'1',true],state:[0,-1,2,'1',true]})) {
        for (const v of values) invalid.push([{...good, [name]:v}]);
    }
    for (const rows of invalid) assert.deepEqual(run(rows, []),
        {calls:['./health.sql'], logs:['t08c-tx-failed'], failed:true});
    for (const v of [0,32768,true,'71',71.5]) {
        assert.deepEqual(run([good], [], v).calls, ['./health.sql']);
        assert.deepEqual(run([good], [], 71, v).calls, ['./health.sql']);
    }
    const g = run([{...good, spid:81}], [1,1], 81);
    assert.equal(g.logs[0], 't08c-tx-ok');
    if (logical_id === 501) {
        assert.equal(g.failed, false);
        assert.deepEqual(g.calls, ['./health.sql','./first.sql','./second.sql']);
    } else {
        assert.equal(g.failed, true); // 2文目が通常復帰した対照も共有Txを失敗にする。
        assert.deepEqual(g.calls, logical_id === 201 ? ['./health.sql','pair'] : ['./health.sql','./first.sql','second']);
    }
    if (logical_id !== 201) {
        for (const count of [0,2,-1,true,'1',null,undefined]) {
            const result = run([good], [count,1]);
            assert.equal(result.failed, true);
            assert.deepEqual(result.calls, ['./health.sql','./first.sql']);
        }
    }
}
"""
        subprocess.run(["node", "-e", script], cwd=HERE, check=True)

    def test_frame_classes(self):
        valid = frame(normal({"completed": True}))
        fixed = frame(t05.ERROR)
        for raw, expected in (
            (valid, ("single", "valid", "2.0", "match", "normal", "possible")),
            (fixed, ("single", "valid", "2.0", "match", "fixed_error", "no_payload")),
            (frame(normal({}), 4), ("single", "valid", "2.0", "mismatch", "invalid", "unknown")),
            (frame(normal({}), True), ("single", "valid", "2.0", "unknown", "invalid", "unknown")),
            (frame(normal({}), version="1.0"), ("single", "valid", "other", "match", "invalid", "unknown")),
            (valid[:8], ("fragment", "invalid", "unknown", "unknown", "unknown", "unknown")),
            (fixed[:-1], ("fragment", "valid", "unknown", "unknown", "unknown", "unknown")),
            (b"garbled\n", ("single", "invalid", "unknown", "unknown", "invalid", "unknown")),
            (fixed + valid, ("multiple", "valid", "unknown", "unknown", "unknown", "unknown")),
            (fixed + valid[:8], ("multiple", "mixed", "unknown", "unknown", "unknown", "unknown")),
            (b"", ("unknown",)*6),
        ):
            with self.subTest(expected=expected):
                self.assertEqual(tuple(frame_shape(raw, 5, []).values()), expected)

    def test_error_and_malformed_envelopes(self):
        for body, kind in ((dict(t05.ERROR, isError=1), "invalid"), (dict(isError=True), "invalid"),
                           (dict(t05.ERROR, content=[dict(type="text", text="fixture-error")]), "other_error"),
                           (dict(normal({"n": True}), structuredContent={"n": 1}), "invalid")):
            self.assertEqual(frame_shape(frame(body), 5, [])["response"], kind)
        rpc = dict(id=5, jsonrpc="2.0", error=dict(code=12, message="fixture-error"))
        self.assertEqual(frame_shape(json.dumps(rpc).encode()+b"\n", 5, [])["response"], "other_error")

    def test_counts_and_progress(self):
        for value, label in [(0,"zero"), (1,"one"), (2,"other"), (-1,"other"), (True,"unknown"), (None,"unknown")]:
            log = dict(level="DEBUG", msg="sql_mutation_completed", api="pair", file=str(HERE/"first.sql"),
                       rows_affected=value)
            with self.subTest(label=label):
                self.assertEqual(counts_and_progress([log],"D02-multi",HERE)["first"], label)
                self.assertEqual(counts_and_progress([log, log],"D02-multi",HERE)["first"], "ambiguous")
        logs = [dict(level="DEBUG", msg="script_console", message="t08c-"+s)
                for s in ("tx-ok","first-one","second-zero")]
        self.assertEqual(counts_and_progress(logs, "D05", HERE),
                         dict(first="one", second="zero", tx="match", js_progress=["match","first-one","second-zero"]))

    def test_pipe_stop_and_saved_classification(self):
        for raw, response in ((frame(normal({"completed":True})), "normal"), (frame(t05.ERROR), "fixed_error"),
                              (b"{", "unknown"), (frame(t05.ERROR, 4), "invalid"),
                              (b"x\n", "invalid"), (frame(t05.ERROR)*2, "unknown")):
            for cleanup_error in (False, True):
                with self.subTest(response=response, cleanup_error=cleanup_error):
                    def zero_counts(work):
                        return b"".join(json.dumps(dict(level="DEBUG", msg="sql_mutation_completed", api="pair",
                                          file=str(work / (step + ".sql")), rows_affected=0)).encode() + b"\n"
                                        for step in ("first", "second"))
                    report, events = self.stopped(raw, cleanup_error, zero_counts)
                    row, = report["runs"]
                    self.assertEqual(row["cut_check"]["buffer_at_detection"], "fragment")
                    self.assertEqual(row["early_stdout"]["response"], response)
                    self.assertEqual((row["early_stdout"]["first"], row["early_stdout"]["second"]), ("zero", "zero"))
                    self.assertIs(row["early_stdout"]["fault_cut"], False)
                    self.assertIs(row["response_received"], False)
                    self.assertEqual(report["privacy"], "未確認")
                    self.assertEqual(report["cleanup"], "未確認" if cleanup_error else "確認済み")
                    self.assertEqual([e[0] for e in events], ["release","rows","cleanup"])

    def stopped(self, raw, cleanup_error=False, log=b""):
        def drive(session, relay, observer, work, markers, report):
            row = dict(case="D02-multi", id=5, status="FAIL", generation=1, response_received=False)
            report["runs"].append(row)
            session.cut_row = row
            session.errors.extend(log(work) if callable(log) else log)
            # 模擬製品catがパイプへ返した時点で同期して、停止と回収・保存まで通す。
            session.child.stdin.write(raw)
            session.child.stdin.flush()
            self.assertTrue(select.select([session.child.stdout], [], [], 2)[0])
            session.check_before_cut(row, "切断直前")
        code, report, events = diagnostic_run(None, drive_case=drive, cleanup_error=cleanup_error)
        self.assertEqual((code,report["reason"]), (1,"切断前の製品stdoutデータ"))
        self.assertEqual(report["runs"][0]["first_failure"], report["reason"])
        self.assertIs(report["reaped"], True)
        self.assertIs(report["fixtures_removed"], True)
        return report, events

    def test_secret_in_complete_multiple_and_fragment(self):
        protected = b"synthetic-only"
        encoded = frame(normal({"s":"synthetic-only"})).replace(protected, br"\u0073ynthetic-only")
        for raw in (protected, encoded, frame(t05.ERROR)+encoded):
            with self.subTest(length=len(raw)):
                report, _ = self.stopped(raw, cleanup_error=True)
                self.assertNotIn("early_stdout", report["runs"][0])
                self.assertEqual(report["output_inspection_failure"], "privacy")
                self.assertEqual(report["privacy"], "FAIL")
                self.assertNotIn(protected, json.dumps(report).encode())

    def test_secret_precedes_other_stream_parse_failure(self):
        secret = frame(normal({"s":"synthetic-only"})).replace(b"synthetic-only", br"\u0073ynthetic-only")
        for stdout, stderr in [(secret, b"bad-json"), (b"\xff", secret)]:
            report, _ = self.stopped(stdout, log=stderr)
            self.assertEqual(report["output_inspection_failure"], "privacy")
            self.assertEqual(report["privacy"], "FAIL")
            self.assertNotIn("early_stdout", report["runs"][0])
