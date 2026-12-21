const nyanAcceptedParams = {"logical_id":0,"product_spid":0,"observer_spid":0};
const args = {logical_id:nyanAllParams.logical_id};
checkWriteTx(nyanAllParams);
if (args.logical_id !== 202) throw new Error("対象ケース不一致");
writeOne("./first.sql", args, "first");
nyanCallMe({api:"second", logical_id:args.logical_id});
throw new Error("共有JSの切断不成立");
