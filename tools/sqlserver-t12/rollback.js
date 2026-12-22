const first = nyanRunSQL("./insert.sql", {id: 31});
if (first.rowsAffected !== 1) throw new Error("先行更新件数");
console.log("t12-first-one");
try {
    nyanCallMe({api: "grandchild"});
} catch (err) {
    console.log("t12-parent-caught");
}
({attempted: true});
