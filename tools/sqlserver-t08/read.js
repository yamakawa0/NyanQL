const nyanAcceptedParams = {"lane":""};
const lane = nyanAllParams.lane;
const inputs = {
    left:         {request_id:1, ids:[10],          label:"左・山田'O"},
    right:        {request_id:2, ids:[23,21,22],    label:"右・佐藤'O"},
    left_filter:  {request_id:3, ids:[10,24],       label:"左・山田'O"},
    right_filter: {request_id:4, ids:[23,21,22,11], label:"右・佐藤'O"}
};
if (typeof lane !== "string" || !Object.prototype.hasOwnProperty.call(inputs, lane)) throw new Error("未知の入力");
globalThis.requestLane = lane;
const args = inputs[lane];
const direct = nyanRunSQL("./lookup.sql", args);
const child = nyanCallMe(Object.assign({api:"lookup"}, args));
({lane:globalThis.requestLane, direct:direct, nested:child.result})
