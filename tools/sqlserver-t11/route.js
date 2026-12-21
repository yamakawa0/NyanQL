// 対象と経路は一時資材の生成時に固定。例外本文をログに流さない。
function readCase(route, query) {
    try {
        if (route === "a") return nyanCallMe({api: query});
        return {value: nyanRunSQL("./" + query + ".sql", {})};
    } catch (err) {
        const prefix = route === "a" ? "failed to format SQL result for API " + query + ": "
                                     : "error converting rows to JSON: ";
        if (err === prefix + "SQL result exceeds the maximum row count of 3")
            console.log("t11-" + route + "-" + query + "-rows");
        if (err === prefix + "SQL result exceeds the maximum JSON size of 1024 bytes")
            console.log("t11-" + route + "-" + query + "-bytes");
        throw err;
    }
}
