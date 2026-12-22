WITH picked AS (SELECT id, label FROM t12_rows WHERE id IN (/*ids*/1))
SELECT id AS id, label AS label FROM picked ORDER BY id;
