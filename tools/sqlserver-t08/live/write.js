const nyanAcceptedParams = {"lane":""};
const lane = nyanAllParams.lane;
if (lane !== "good" && lane !== "duplicate") throw new Error("未知の入力");
const args = lane === "good"
    ? {api:"pair", key1:31, label1:"正常一", key2:32, label2:"正常二"}
    : {api:"pair", key1:41, label1:"取消一", key2:41, label2:"取消二"};
try {
    nyanCallMe(args);
} catch (err) {
    console.log(err === "failed to execute SQL statement for API pair: SQL ServerのSQL実行に失敗しました（エラー番号2627）"
        ? "t08-sqlserver-duplicate" : "cause-unknown");
    throw err;
}
