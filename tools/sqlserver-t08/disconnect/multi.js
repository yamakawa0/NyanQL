const nyanAcceptedParams = {"logical_id":0,"product_spid":0,"observer_spid":0};
const args = {logical_id:nyanAllParams.logical_id};
checkWriteTx(nyanAllParams);
if (args.logical_id === 201) {
    nyanCallMe({api:"pair", logical_id:args.logical_id});
    // D02は2文目の送信前に切断する。予期せず戻った場合も共有TxをCommitしない。
    throw new Error("複数SQLの切断不成立");
} else if (args.logical_id === 501) {
    writeOne("./first.sql", args, "first");
    writeOne("./second.sql", args, "second");
} else {
    throw new Error("対象ケース不一致");
}
({completed:true});
