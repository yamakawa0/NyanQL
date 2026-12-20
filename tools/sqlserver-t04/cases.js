// MCPからはケース名だけを受け、試験対象のAPIと合成入力はここで固定する。
const nyanAcceptedParams = {case_id: ""};
function boundary(api, count, extra) {
    const ids = Array.from({length: count}, (_, i) => i + 1);
    return nyanCallMe(Object.assign({api: api, ids: ids}, extra));
}
function executeCase(id) {
    switch (id) {
    case "01-single": return nyanCallMe({api: "single", id: 47});
    case "01-mixed": return nyanCallMe({api: "mixed", id: 71, name: "山田", flag: true});
    case "02-repeat": return nyanCallMe({api: "repeat_values", ids: [20, 10], lo: 10, hi: 25});
    case "03-empty": return nyanCallMe({api: "customers", ids: [], name: "山田"});
    case "03-one": return nyanCallMe({api: "customers", ids: [20], name: "山田"});
    case "03-author": return nyanCallMe({api: "customers", ids: [10, 20], name: "山田"});
    case "03-duplicates": return nyanCallMe({api: "customers", ids: [20, 20, 30], name: "山田"});
    case "04-both": return nyanCallMe({api: "conditional", ids: [10], minimum: 30});
    case "04-first": return nyanCallMe({api: "conditional", ids: [20]});
    case "04-second": return nyanCallMe({api: "conditional", minimum: 30});
    case "04-neither": return nyanCallMe({api: "conditional"});
    case "04-adjacent": return nyanCallMe({api: "adjacent", v: "chosen"});
    case "04-default": return nyanCallMe({api: "adjacent"});
    case "05-null": return nyanCallMe({api: "nullable", v: null});
    case "05-missing": return nyanCallMe({api: "nullable"});
    case "05-empty": return nyanCallMe({api: "nullable", v: ""});
    case "05-zero": return nyanCallMe({api: "falsy", v: 0});
    case "05-false": return nyanCallMe({api: "falsy", v: false});
    case "06-quoted": return nyanCallMe({api: "quoted", real: 37});
    case "07-japanese": return nyanCallMe({api: "names", name: "山田"});
    case "07-apostrophe": return nyanCallMe({api: "names", name: "O'Brien"});
    case "07-condition": return nyanCallMe({api: "names", name: "amount = total"});
    case "07-comment": return nyanCallMe({api: "names", name: "/*note*/"});
    case "07-symbol": return nyanCallMe({api: "names", name: "@p17"});
    case "07-no-match": return nyanCallMe({api: "names", name: "unknown"});
    case "08-2097": return boundary("boundary", 2097, {});
    case "08-2098": case "08-recover-array": return boundary("boundary", 2098, {});
    case "08-over-array": return boundary("boundary", 2099, {});
    case "08-extra": case "08-recover-extra": return boundary("boundary_extra", 2097, {minimum: 2});
    case "08-over-extra": return boundary("boundary_extra", 2098, {minimum: 2});
    case "08-exclude": case "08-recover-if": return boundary("boundary_if", 2098, {});
    case "08-include-control": return boundary("boundary_if", 2097, {minimum: 2});
    case "08-over-if": return boundary("boundary_if", 2098, {minimum: 2});
    default: throw new Error("未知の試験ケース");
    }
}
executeCase(nyanAllParams.case_id);
