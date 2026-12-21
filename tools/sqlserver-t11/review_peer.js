// 回帰専用。生成済み経路JSを実行し、子が実際に受けた要求IDを独立に記録する。
const fs = require("fs");
const net = require("net");
const vm = require("vm");
const [plan, history, controlFD] = process.argv.slice(2);
const {samples, faults} = JSON.parse(fs.readFileSync(plan));
const boundary = JSON.parse(fs.readFileSync("config.json")).sqlResultLimits.maxRows === 3;
const control = new net.Socket({fd: Number(controlFD), readable: true, writable: true});
const sources = {};
for (const route of ["a", "b"]) sources[route] = new vm.Script(fs.readFileSync("route_" + route + ".js", "utf8"));
const write = (fd, value) => fs.writeSync(fd, JSON.stringify(value) + "\n");
const event = message => ({msg: "script_console", message});
const fixed = () => ({isError: true, content: [{type: "text", text: "Tool execution failed"}]});
let pending = "", remainder = "", nextPartial;
function emitEarly(command) {
    const line = JSON.stringify(event(command.marker)) + "\n";
    if (command.kind === "fragment") {
        fs.writeSync(2, line.slice(0, -4));
        remainder = line.slice(-4);
    } else if (command.kind === "finish") {
        fs.writeSync(2, remainder);
        remainder = "";
    } else {
        fs.writeSync(2, line);
    }
    control.write("!");
}
// 親は1指示ずつACKを待つ。部分送信条件では子がstdin断片を実際に読むまでACKしない。
require("readline").createInterface({input: control}).on("line", line => {
    const command = JSON.parse(line);
    if (command.kind === "partial" && !pending.length) nextPartial = command;
    else emitEarly(command);
});
function business(msg) {
    const {name, arguments: input} = msg.params;
    const route = name.slice(-1), sample = samples[input.case_id];
    const fault = boundary && faults[route + input.case_id];
    fs.appendFileSync(history, msg.id + "\n");
    function query(api) {
        if (api !== "q_" + input.case_id.toLowerCase()) throw Error("対象SQL相違");
        let rows = JSON.parse(JSON.stringify(sample.rows));
        if (boundary && sample.reject) {
            if (!fault) {
                const prefix = route === "a" ? "failed to format SQL result for API " + api + ": "
                                             : "error converting rows to JSON: ";
                throw prefix + (sample.reject === "rows" ? "SQL result exceeds the maximum row count of 3"
                                                         : "SQL result exceeds the maximum JSON size of 1024 bytes");
            }
            if (fault === "short") {
                if (input.case_id === "C03") rows.pop();
                if (input.case_id === "D03") rows[0].pad = rows[0].pad.slice(0,-1);
                if (input.case_id === "D05") rows[0].bin = Buffer.alloc(759,250).toString("base64");
                if (input.case_id === "D07") rows[1].v = rows[1].v.slice(0,-1);
            } else if (fault === "empty") rows = [];
            else if (fault === "null") rows = null;
            else if (fault === "wrong") rows = [{n:true}, ...rows.slice(1)];
            else if (fault !== "full") throw "模擬SQLの別原因";
        }
        return rows;
    }
    try {
        const body = sources[route].runInNewContext({
            nyanAllParams: input,
            nyanCallMe: args => ({success:true, status:200, result:query(args.api)}),
            nyanRunSQL: path => query(path.slice(2,-4)),
            console: {log: message => write(2, event(message))}
        });
        return {structuredContent:body, content:[{type:"text",text:JSON.stringify(body)}]};
    } catch (_) {
        const result = fixed();
        if (fault === "mixed") {
            const rows = sample.rows.slice(0,3);
            result.structuredContent = route === "a" ? {success:true,status:200,result:rows} : {value:rows};
        }
        if (fault === "extra") result.other = 1;
        if (fault === "block_extra") result.content[0].other = 1;
        if (fault === "foreign") result.content[0].text = "synthetic error";
        if (fault === "malformed") result.content = [];
        if (fault === "broken") return {content:[{type:"text",text:"{"}], structuredContent:{}};
        if (fault === "discordant") return {content:[{type:"text",text:'{"value":[]}'}], structuredContent:{}};
        return result;
    }
}
write(2, {msg:"starting",binary_version:"sqlserver-test-efb9386",go_version:"go1.27.4"});
process.stdin.setEncoding("utf8");
process.stdin.on("data", chunk => {
    pending += chunk;
    if (nextPartial) { emitEarly(nextPartial); nextPartial = undefined; }
    while (pending.includes("\n")) {
        const split = pending.indexOf("\n");
        const msg = JSON.parse(pending.slice(0, split));
        pending = pending.slice(split+1);
        let result;
        if (msg.method === "notifications/initialized") continue;
        if (msg.method === "initialize") result = {protocolVersion:"2025-11-25",
            serverInfo:{name:"t11",version:"sqlserver-test-efb9386"},capabilities:{tools:{}}};
        else if (msg.method === "tools/list") result = {tools:["route_a","route_b"].map(name => ({
            name, inputSchema:{type:"object",properties:{case_id:{type:"string"},nyan_mode:{type:"string",enum:["","checkOnly"]}}}
        }))};
        else result = business(msg);
        write(1, {jsonrpc:"2.0",id:msg.id,result});
    }
});
process.stdin.on("end", () => { write(2,{msg:"mcp_stdio_stopped"}); control.destroy(); });
