// MCPから渡せるAPI名・ファイル名は一時DB用の固定一覧に限定する。
const nyanAcceptedParams = {route: "", op: "", input: {}};
const {route, op, input} = nyanAllParams;
const allowed = ["bind","nullable","pick","branch","all_rows","joined","aggregate","subquery",
                 "cte","limit_ids","engine","native","types","insert_one","update_one","delete_one","pair",
                 "js_pair","js_throw","js_caught"];
function runCase() {
    if (!allowed.includes(op) || !["child","direct"].includes(route)) throw new Error("試験入力");
    try {
        if (route === "child") return nyanCallMe(Object.assign({}, input, {api: op}));
        if (op.startsWith("js_")) {
            const first = nyanRunSQL("./insert_one.sql", input);
            if (first.rowsAffected !== 1) throw new Error("先行件数");
            console.log("t13-first-one");
            if (op === "js_throw") {
                console.log("t13-throw");
                throw new Error("t13-intentional");
            }
            try {
                return nyanRunSQL("./second.sql", input);
            } catch (e) {
                if (op !== "js_caught") throw e;
                const engine = duplicateEngine(e, "error executing SQL query: ");
                if (!engine) throw e;
                console.log("t13-duplicate-caught-" + engine);
                return {unexpectedSuccess: true};
            }
        }
        return nyanRunSQL("./" + op + ".sql", input);
    } catch (e) {
        const prefix = route === "child" ? "failed to execute SQL statement for API " + op + ": " : "error executing SQL query: ";
        if (e === "error converting rows to JSON: SQL result exceeds the maximum row count of 1")
            console.log("t13-row-limit");
        if (e === "error converting rows to JSON: SQL result exceeds the maximum JSON size of 10 bytes")
            console.log("t13-byte-limit");
        const engine = duplicateEngine(e, prefix);
        if (engine) console.log("t13-duplicate-" + engine);
        throw e;
    }
}
function duplicateEngine(e, prefix) {
    if (e === prefix + "UNIQUE constraint failed: items.id") return "sqlite";
    if (e === prefix + 'Constraint Error: Duplicate key "id: 1" violates primary key constraint.') return "duckdb";
    return "";
}
({value: runCase()});
