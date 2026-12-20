// SQL、API名、書込み値は試験資材に固定する。
const nyanAcceptedParams = {route: "", step: ""};
function outputCase(route, step) {
    if (route !== "a" && route !== "b") throw new Error("未知の経路");
    let op, args;
    switch (step) {
    case "insert_one":  op = "single"; args = {key:"K1", label:"山田"}; break;
    case "insert_two":  op = "multi"; args = {key:"K2", label:"O'Brien", key2:"K3", label2:"第三"}; break;
    case "update":      op = "change"; args = {key:"K1", label:"更新"}; break;
    case "delete":      op = "remove"; args = {key:"K3"}; break;
    case "update_zero": op = "change"; args = {key:"K0", label:"なし"}; break;
    case "delete_zero": op = "remove"; args = {key:"K0"}; break;
    case "into_only":   op = "into_only"; args = {key:"K1", label:"退避後"}; break;
    case "both":        op = "both"; args = {key:"K2", label:"併用後"}; break;
    case "cte":         op = "cte"; args = {key:"K1", label:"CTE後"}; break;
    case "pseudo":      op = "pseudo"; args = {key:"K2"}; break;
    case "mixed":       op = "mixed"; args = {key:"K2", label:"実句"}; break;
    case "duplicate":   op = "multi"; args = {key:"K4", label:"部分", key2:"K1", label2:"重複"}; break;
    case "recover":     op = "change"; args = {key:"K1", label:"回復"}; break;
    case "clear_items": op = "clear_items"; args = {}; break;
    case "clear_audit": op = "clear_audit"; args = {}; break;
    default: throw new Error("未知の操作");
    }
    if (route === "a") return nyanCallMe(Object.assign({api:op}, args));
    return {value:nyanRunSQL("./" + op + ".sql", args)};
}
outputCase(nyanAllParams.route, nyanAllParams.step);
