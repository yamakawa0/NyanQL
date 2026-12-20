// 呼出元に表名、SQL、API名、任意の書込み値を指定させない。
const nyanAcceptedParams = {route: "", step: ""};
function mutation(route, step) {
    if (route !== "a" && route !== "b") throw new Error("未知の経路");
    let op, args;
    switch (step) {
    case "insert": op = "insert"; args = {first: 10, left: "山田", second: 20, right: "O'Brien"}; break;
    case "update": op = "update"; args = {id: 10, label: "更新"}; break;
    case "update_zero": op = "update"; args = {id: 90, label: "対象外"}; break;
    case "duplicate": op = "insert"; args = {first: 30, left: "部分挿入", second: 20, right: "重複"}; break;
    case "recover": op = "update"; args = {id: 20, label: "回復"}; break;
    case "delete_one": op = "delete"; args = {id: 10}; break;
    case "delete_zero": op = "delete"; args = {id: 90}; break;
    case "delete_last": op = "delete"; args = {id: 20}; break;
    default: throw new Error("未知の操作");
    }
    if (route === "a") return nyanCallMe(Object.assign({api: "a_" + op}, args));
    return nyanRunSQL("./b_" + op + ".sql", args);
}
mutation(nyanAllParams.route, nyanAllParams.step);
