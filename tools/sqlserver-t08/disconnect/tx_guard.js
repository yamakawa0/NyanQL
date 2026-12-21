// 各世代の正常対照と、この要求の最初のSQLが使った共有Txを照合する。
function checkWriteTx(params) {
    function spid(n) { return Number.isInteger(n) && n >= 1 && n <= 32767; }
    try {
        const rows = nyanRunSQL("./health.sql", {});
        const row = Array.isArray(rows) && rows.length === 1 && rows[0];
        if (!row || typeof row !== "object" || Array.isArray(row) ||
            Object.keys(row).length !== 4 ||
            !["probe", "spid", "depth", "state"].every(k => Object.prototype.hasOwnProperty.call(row, k)) ||
            row.probe !== 1 || row.depth !== 1 || row.state !== 1 ||
            !spid(row.spid) || !spid(params.product_spid) || !spid(params.observer_spid) ||
            row.spid !== params.product_spid || row.spid === params.observer_spid) {
            throw new Error("共有Tx照合不一致");
        }
    } catch (_) {
        console.log("t08c-tx-failed");
        throw new Error("書込み前の共有Tx未確認");
    }
    console.log("t08c-tx-ok");
}

// 件数が公開される直接SQL経路では、次の書込み・Commitより先に停止する。
function writeOne(file, args, step) {
    const result = nyanRunSQL(file, args);
    const n = result == null ? undefined : result.rowsAffected;
    const count = n === 1 ? "one" : n === 0 ? "zero" : Number.isInteger(n) ? "other" : "unknown";
    console.log("t08c-" + step + "-" + count);
    if (n !== 1) throw new Error("書込み件数不一致");
}
