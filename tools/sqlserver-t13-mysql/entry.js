const nyanAcceptedParams = {route: "", op: "", input: {}};
const {route, op, input} = nyanAllParams;
const queries = ["engine","bind","nullable","pick","branch","all_rows","joined","aggregate","subquery",
    "cte","native","types","insert_one","update_one","delete_one","scalar","quoted","short_row","limit_ids"];
const duplicate = 'Error 1062 (23000): Duplicate entry \'1\' for key \'items.PRIMARY\'';
function run() {
    try {
        if (route === "child" && (queries.includes(op) || op === "pair"))
            return nyanCallMe(Object.assign({}, input, {api: op}));
        if (route !== "direct") throw new Error("経路不正");
        if (queries.includes(op)) return nyanRunSQL("./" + op + ".sql", input);
        if (!["js_pair","js_throw","js_caught"].includes(op)) throw new Error("操作不正");
        if (nyanRunSQL("./insert_one.sql", input).rowsAffected !== 1) throw new Error("先行件数");
        console.log("t13-first-one");
        if (op === "js_throw") {
            console.log("t13-throw");
            throw new Error("t13-intentional");
        }
        try {
            return nyanRunSQL("./second.sql", input);
        } catch (e) {
            if (op !== "js_caught" || e !== "error executing SQL query: " + duplicate) throw e;
            console.log("t13-duplicate-caught-mysql");
            return {unexpectedSuccess: true};
        }
    } catch (e) {
        const prefix = route === "child" ? "failed to execute SQL statement for API " + op + ": " : "error executing SQL query: ";
        if (e === prefix + duplicate) console.log("t13-duplicate-mysql");
        if (e === "error converting rows to JSON: SQL result exceeds the maximum row count of 1") console.log("t13-row-limit");
        if (e === "error converting rows to JSON: SQL result exceeds the maximum JSON size of 10 bytes") console.log("t13-byte-limit");
        throw e;
    }
}
({value: run()});
