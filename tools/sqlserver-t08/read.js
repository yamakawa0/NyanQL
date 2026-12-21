const nyanAcceptedParams = {"lane":""};
const lane = nyanAllParams.lane;
if (lane !== "left" && lane !== "right") throw new Error("未知の入力");
globalThis.requestLane = lane;
const args = lane === "left"
    ? {request_id:1, ids:[10], label:"左・山田'O"}
    : {request_id:2, ids:[23,21,22], label:"右・佐藤'O"};
const direct = nyanRunSQL("./lookup.sql", args);
const child = nyanCallMe(Object.assign({api:"lookup"}, args));
({lane:globalThis.requestLane, direct:direct, nested:child.result})
