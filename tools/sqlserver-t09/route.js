// 経路と操作は登録した各ツールで固定する。再取得に渡すのは独立キーのみ。
function preciseOperation(route, operation, params) {
    let result;
    if (route === "a") {
        const reply = nyanCallMe(Object.assign({api: "sql_" + operation}, params));
        if (reply.success !== true) return reply;
        if (reply.status !== 200) throw new Error("SQL API応答");
        result = reply.result;
    } else {
        if (operation !== "read" && !validPreciseValues(params.id, params.amount)) {
            return {success: false, status: 400, error: "呼出元JSの精密数値検証"};
        }
        result = nyanRunSQL("./" + operation + ".sql", params);
    }
    if (operation === "save") return {write: result};
    if (!Array.isArray(result) || result.length !== 1 ||
        result[0] === null || typeof result[0] !== "object" ||
        typeof result[0].id !== "string" || typeof result[0].amount !== "string") {
        throw new Error("精密数値のJS型");
    }
    if (operation === "read" && (Object.keys(result[0]).length !== 3 || !Number.isSafeInteger(result[0].case_key))) {
        throw new Error("再取得行の列・キー型");
    }
    return {rows: result, js_strings: true};
}
