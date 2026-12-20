// 回帰試験専用のstdio子プロセス。DBは親が所有する一時SQLiteだけを開く。
const fs = require("node:fs");
const path = require("node:path");
const readline = require("node:readline");
const vm = require("node:vm");
const {DatabaseSync} = require("node:sqlite");
const [target, fault, dialect, trace] = process.argv.slice(2, 6);
const work = path.dirname(process.argv[process.argv.indexOf("--config") + 1]);
const db = new DatabaseSync("offline.sqlite");
const script = new vm.Script(fs.readFileSync("cases.js", "utf8"));
const prefixB = "failed to execute SQL statement for API pair: ";
const prefixC = "error executing SQL query: ";
const publicError = "SQL ServerのSQL実行に失敗しました";
const common = {isError:true, content:[{type:"text", text:"Tool execution failed"}]};
// pair-exec-errorは修正前のJSとの比較用。修正後の判定器は受理しない。
const markers = new Set(["t07-first-one", "t07-enter-second", "t07-caught", "t07-pair-exec-error"]);
for (const route of ["b", "c"]) {
    for (const cause of ["unconfirmed", "sqlserver-not-null", "sqlserver-primary-key", "sqlite-not-null", "sqlite-primary-key"]) {
        markers.add("t07-" + route + "-" + cause);
    }
}

function log(msg, fields = {}) {
    process.stderr.write(JSON.stringify({msg, level:"DEBUG", ...fields}) + "\n");
}
function record(entry) {
    fs.appendFileSync(trace, JSON.stringify(entry) + "\n");
}
function numbered(n) {
    return publicError + "（エラー番号" + n + "）";
}
function replacement(prefix, wanted) {
    const table = db.prepare("SELECT name FROM sqlite_master WHERE type='table'").get().name;
    const sqlite = wanted === 515 ? "NOT NULL constraint failed: " + table + ".label" : "UNIQUE constraint failed: " + table + ".id";
    switch (fault) {
        case "deadlock": return prefix + numbered(1205);
        case "swapped": return prefix + numbered(wanted === 515 ? 2627 : 515);
        case "statement-end": return prefix + numbered(3621);
        case "unnumbered": return prefix + publicError;
        case "missing-file": return "failed to read SQL file second.sql";
        case "conversion": return "SQL conversion failed";
        case "business": return new Error(prefix + numbered(wanted));
        case "digits": return "business exception " + wanted;
        case "timeout": return prefix + "context deadline exceeded";
        case "cancel": return prefix + "context canceled";
        case "connection": return prefix + "SQL Serverへの接続に失敗しました";
        case "private": return prefix + numbered(wanted) + " t07-private-sample";
        case "first": return prefix + numbered(wanted);
        case "wrong-route": return (prefix === prefixB ? prefixC : prefixB) + numbered(wanted);
        case "other-dialect": return prefix + (dialect === "sqlite" ? numbered(wanted) : sqlite);
        case "other-table": return prefix + sqlite.replace(table, "other_table");
        case "other-column": return prefix + sqlite + "_other";
        default: throw new Error("未知の合成条件");
    }
}
function call(args) {
    const {route, step} = args;
    record({request: route + "/" + step});
    let failed = false;
    function exec(file, params) {
        const first = file === "first.sql";
        record({attempt:first ? "first" : "second"});
        const prefix = route === "b" ? prefixB : prefixC;
        if (target === route + "/" + step && (fault === "first" ? first : !first)) {
            failed = true;
            throw replacement(prefix, step === "not_null" ? 515 : 2627);
        }
        const values = [];
        const sql = fs.readFileSync(file, "utf8").replace(/\/\*(\w+)\*\/'[^']*'/g, (_, key) => {
            values.push(params[key]);
            return "?";
        });
        try {
            const result = db.prepare(sql).run(...values);
            if (route === "b") log("sql_mutation_completed", {api:"pair", file:path.join(work, file), rows_affected:result.changes});
            return {rowsAffected:result.changes};
        } catch (err) {
            failed = true;
            if (err.errcode !== 1299 && err.errcode !== 1555) throw new Error("想定外のSQLite失敗");
            throw prefix + (dialect === "sqlite" ? err.message : numbered(err.errcode === 1299 ? 515 : 2627));
        }
    }
    db.exec("BEGIN");
    let body;
    try {
        body = script.runInNewContext({
            nyanAllParams:args,
            nyanCallMe(params) {
                exec("first.sql", params);
                exec("second.sql", params);
                return {success:true, status:200, result:{}};
            },
            nyanRunSQL(file, params) { return exec(path.basename(file), params); },
            console:{log(message) {
                // 生の例外を受けた場合は親へ転記せず、試験だけを失敗させる。
                if (!markers.has(message)) {
                    record({unsafeLog:true});
                    throw new Error("未許可ログ");
                }
                log("script_console", {message});
            }}
        });
    } catch (_) {
        failed = true;
    }
    db.exec(failed ? "ROLLBACK" : "COMMIT");
    return failed ? common : {content:[{type:"text", text:JSON.stringify(body)}], structuredContent:body};
}
log("starting", {go_version:"go1.27.4", binary_version:"sqlserver-test-efb9386"});
for (const event of ["config_loaded", "api_config_loaded", "mcp_stdio_starting"]) log(event);
const lines = readline.createInterface({input:process.stdin});
lines.on("line", line => {
    const msg = JSON.parse(line);
    let result;
    switch (msg.method) {
        case "initialize":
            result = {protocolVersion:"2025-11-25", serverInfo:{name:"t07", version:"sqlserver-test-efb9386"}, capabilities:{tools:{}}};
            break;
        case "notifications/initialized": return;
        case "tools/list": result = {tools:[{name:"transaction", inputSchema:{type:"object"}}]}; break;
        case "tools/call": result = call(msg.params.arguments); break;
        default: throw new Error("未知の要求");
    }
    process.stdout.write(JSON.stringify({jsonrpc:"2.0", id:msg.id, result}) + "\n");
});
lines.on("close", () => { db.close(); log("mcp_stdio_stopped"); });
