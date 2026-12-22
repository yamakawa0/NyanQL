const target = nyanAllParams.target;
if (!["array_a", "array_b", "in_only", "distinct_names", "same_name", "expressions", "conditional", "quoted"].includes(target)) throw new Error("固定ケース外");
({rows: nyanRunSQL("./" + target + ".sql", nyanAllParams.args)});
