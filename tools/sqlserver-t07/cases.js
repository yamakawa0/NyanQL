// 書込み対象と合成入力は固定。利用者入力は経路名とケース名だけを受ける。
const nyanAcceptedParams = {"route":"","step":""};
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
                // 固定製品のExec失敗分岐だけを識別し、例外本文は出力しない。
                if (typeof err === "string" && err.startsWith("failed to execute SQL statement for API pair: ")) {
                    console.log("t07-pair-exec-error");
                }
                throw err;
            }
        }
        const first = nyanRunSQL("./first.sql", args);
        if (first.rowsAffected !== 1) throw new Error("1件目の更新件数");
        console.log("t07-first-one");
        console.log("t07-enter-second");
        const second = nyanRunSQL("./second.sql", args);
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
