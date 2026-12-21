const nyanAcceptedParams = {"lane":""};
const lane = nyanAllParams.lane;
if (lane !== "good" && lane !== "duplicate") throw new Error("未知の入力");
const args = lane === "good"
    ? {api:"pair", key1:31, label1:"正常一", key2:32, label2:"正常二"}
    : {api:"pair", key1:41, label1:"取消一", key2:41, label2:"取消二"};
try {
    nyanCallMe(args);
} catch (e) {
    if (e === "failed to execute SQL statement for API pair: UNIQUE constraint failed: t08_items.id") {
        console.log("t08-sqlite-duplicate");
    }
    throw e;
}
