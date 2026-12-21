// columnsと経路は生成時に固定する。DBから取得したキーと値をそのまま返す。
function runCase(route, op, input, columns) {
    const col = input.column;
    if (!Object.prototype.hasOwnProperty.call(columns, col)) throw new Error("対象列");
    const args = {case_key: input.case_key};
    if (op === "save") args.value = JSON.parse(input.payload);
    const query = op + "_" + col;
    let result;
    if (route === "a") {
        const reply = nyanCallMe(Object.assign({api: query}, args));
        if (reply.success !== true || reply.status !== 200) throw new Error("内部SQL API");
        result = reply.result;
    } else {
        result = nyanRunSQL("./" + query + ".sql", args);
    }
    if (op === "save") return {write: result};
    if (!Array.isArray(result) || result.length !== 1) throw new Error("返却件数");
    const row = result[0];
    if (!row || Object.keys(row).length !== 2 || !Number.isSafeInteger(row.case_key) ||
        !Object.prototype.hasOwnProperty.call(row, "cell")) throw new Error("返却列");
    const kind = row.cell === null ? "null" : typeof row.cell;
    if (kind !== "null" && kind !== columns[col]) throw new Error("JS型");
    return {row: row, js_type: kind};
}
