// 書込み対象と合成入力は固定。利用者入力は経路名とケース名だけを受ける。
const nyanAcceptedParams = {"route":"","step":""};
// 実DB用原本。SQLite予行だけが一時コピーで今回所有する表名を固定する。
const t07SQLiteTable = null;
function reportSQLFailure(route, err) {
    const prefix = route === "b" ? "failed to execute SQL statement for API pair: " : "error executing SQL query: ";
    const sqlServer = t07SQLiteTable === null;
    const notNull = sqlServer ? "SQL ServerのSQL実行に失敗しました（エラー番号515）"
        : "NOT NULL constraint failed: " + t07SQLiteTable + ".label";
    const primaryKey = sqlServer ? "SQL ServerのSQL実行に失敗しました（エラー番号2627）"
        : "UNIQUE constraint failed: " + t07SQLiteTable + ".id";
    const source = sqlServer ? "sqlserver-" : "sqlite-";
    let cause = "unconfirmed";
    // 厳密等価で文字列型と全文を照合する。例外オブジェクトを文字列化しない。
    if (err === prefix + notNull) cause = source + "not-null";
    if (err === prefix + primaryKey) cause = source + "primary-key";
    console.log("t07-" + route + "-" + cause);
}

function transactionCase(route, step) {
    const steps = ["commit", "not_null", "recover_null", "duplicate",
                   "recover_duplicate", "caught", "recover_caught"];
    const n = steps.indexOf(step) + 1;
    if ((route !== "b" && route !== "c") || n === 0) throw new Error("未知のケース");
    const args = {
        first: route + n + "a", before: "first-" + n,
        second: route + n + (step === "duplicate" || step === "caught" ? "a" : "b"),
        after: step === "not_null" ? "t07-null" : "second-" + n
    };
    function writePair() {
        if (route === "b") {
            try {
                return nyanCallMe(Object.assign({api:"pair"}, args));
            } catch (err) {
                reportSQLFailure("b", err);
                throw err;
            }
        }
        const first = nyanRunSQL("./first.sql", args);
        if (first.rowsAffected !== 1) throw new Error("1件目の更新件数");
        console.log("t07-first-one");
        console.log("t07-enter-second");
        let second;
        try {
            second = nyanRunSQL("./second.sql", args);
        } catch (err) {
            reportSQLFailure("c", err);
            throw err;
        }
        return {first:first.rowsAffected, second:second.rowsAffected};
    }
    if (step !== "caught") return writePair();
    try {
        return writePair();
    } catch (err) {
        console.log("t07-caught");
        return {attemptedSuccess:true};
    }
}
transactionCase(nyanAllParams.route, nyanAllParams.step);
