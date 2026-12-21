const nyanAcceptedParams = {"logical_id": 0};
const args = {logical_id:nyanAllParams.logical_id};
const first = nyanRunSQL("./first.sql", args);
if (first.rowsAffected !== 1) throw new Error("先行件数不一致");
console.log("t08c-first-one");
// 子APIも同一のJS共有Txへ参加する。
nyanCallMe({api:"second", logical_id:args.logical_id});
