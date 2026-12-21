const nyanAcceptedParams = {"step":"","observer_spid":0};
const step = nyanAllParams.step;
function runDeadlineCase() {
    if (step === "recover") return {health:nyanRunSQL("./health.sql", {})};
    if (!["before", "nowait_before", "nowait", "deadline", "after"].includes(step))
        throw new Error("未知の期限試験");
    if (step === "deadline") {
        const written = nyanRunSQL("./first.sql", {key1:51, label1:"期限取消"});
        if (written.rowsAffected !== 1) throw new Error("先行書込み件数");
        console.log("prior-one");
        const state = nyanRunSQL("./health.sql", {});
        const observer = nyanAllParams.observer_spid;
        const validSPID = n => Number.isInteger(n) && n >= 1 && n <= 32767;
        if (!Array.isArray(state) || state.length !== 1) throw new Error("共有Tx行数");
        const row = state[0];
        if (!row || typeof row !== "object" || Array.isArray(row) ||
            Object.keys(row).length !== 4 ||
            !["spid", "depth", "state", "lock_wait"].every(k => Object.prototype.hasOwnProperty.call(row, k)) ||
            !validSPID(observer) || !validSPID(row.spid) || row.spid === observer ||
            row.depth !== 1 || row.state !== 1 || row.lock_wait !== -1) throw new Error("共有Tx状態");
        console.log("enter-target/" + row.spid);
    }
    const nowait = step === "nowait" || step === "nowait_before";
    try {
        return {rows:nyanRunSQL(nowait ? "./nowait.sql" : "./target.sql", {})};
    } catch (err) {
        let cause = "cause-unknown";
        const prefixes = ["error executing SQL query: ", "error converting rows to JSON: ", "error closing SQL rows: "];
        // 実行・行取得・Closeの既存の接頭辞と例外の型を照合する。原文は出力しない。
        if (typeof err === "string") {
            for (const p of prefixes) {
                if (!err.startsWith(p)) continue;
                const detail = err.slice(p.length);
                if (detail === "SQL ServerのSQL実行に失敗しました（エラー番号1222）") cause = "server-lock-timeout";
                else if (/^SQL ServerのSQL実行に失敗しました（エラー番号-?[0-9]+）$/.test(detail)) cause = "other-server-error";
                else if (detail === "SQL Serverへの接続確認が時間切れになりました") cause = "connection-timeout";
                else if (detail === "SQL Serverへのネットワーク接続に失敗しました") cause = "network-error";
            }
        } else if (err !== null && typeof err === "object") {
            const text = String(err);
            if (prefixes.some(p => text === p + "context deadline exceeded")) cause = "sql-deadline";
            if (prefixes.some(p => text === p + "context canceled")) cause = "sql-canceled";
        }
        console.log(cause);
        throw err;
    }
}
runDeadlineCase();
