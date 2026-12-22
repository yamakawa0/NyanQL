// SQLite予行では既存キー1へのINSERTが失敗する。原因を固定識別値だけで親に伝える。
try {
    nyanCallMe({api: "insert_row", id: 1});
} catch (err) {
    if (err === "failed to execute SQL statement for API insert_row: UNIQUE constraint failed: t12_rows.id")
        console.log("t12-child-duplicate");
    throw err;
}
